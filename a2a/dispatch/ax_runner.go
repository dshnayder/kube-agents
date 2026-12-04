package dispatch

import (
	"bufio"
	"bytes"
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

	"github.com/gke-labs/kube-agents/a2a/axexec"
	"github.com/gke-labs/kube-agents/a2a/axgrants"
	"github.com/gke-labs/kube-agents/a2a/lib"
	"github.com/gke-labs/kube-agents/a2a/lib/coreagentwire"
	"github.com/gke-labs/kube-agents/a2a/lib/persona/toolgrant"
)

const (
	// ExecutorAX runs admitted AgentProfile tasks inside ephemeral AX tasks.
	ExecutorAX = "ax"

	axDispatcherManagedByValue = "a2a-dispatcher"
	axLabelProfile             = "kube-agents.gke.io/profile"
	axLabelTaskID              = "kube-agents.gke.io/task-id"
	axLeasePod                 = "ax"
	axCoreAgentBinary          = "/usr/local/bin/core-agent-harness"
	axDefaultPersonaDir        = "/usr/share/kube-agents/persona/platform"
	axDefaultWorkdir           = "/workspace"
	axDefaultModel             = "model-default"
	axDefaultNamespace         = "kubeagents-system"
	axDefaultPlatformAgent     = "platform-agent"
	axDefaultGatewayName       = "kube-agents-agent-gw"
	axDefaultTaskCPU           = "500m"
	axDefaultTaskMemory        = "1Gi"
	axEgressCAPath             = "/run/ate/egress-trust-bundle/trust-bundle.pem"
	axTokenFile                = "/ax/token"
	axActorJWTExpirationSecs   = int64(900)
	axCredentialProxyTLSPort   = 8767
	axCredentialProxyAudience  = "kubeagents-credential-proxy"
	axDefaultReapInterval      = time.Minute
	axDefaultOrphanTTL         = 15 * time.Minute
	axEventPublishTimeout      = 5 * time.Second
)

// AXTaskRequest carries the admitted submission metadata for one AX task run.
type AXTaskRequest struct {
	Profile         string
	Tier            string
	Kind            string
	TaskID          string
	ContextID       string
	CorrelationID   string
	Prompt          string
	TargetCluster   string
	TargetNamespace string
	Deadline        time.Time
	Envelope        *lib.Envelope
}

// ProfileAXRunner executes one admitted AgentProfile task in an ephemeral AX task.
type ProfileAXRunner interface {
	Execute(ctx context.Context, req AXTaskRequest) error
}

// AXProfileRunnerConfig configures AXProfileRunner.
type AXProfileRunnerConfig struct {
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
	ReapInterval           time.Duration
	OrphanTTL              time.Duration
	Bus                    *lib.Client
	GrantKV                jetstream.KeyValue
	RequireGrants          bool
	Client                 *axexec.Client
	Logger                 *slog.Logger
	Now                    func() time.Time
}

func (c *AXProfileRunnerConfig) applyDefaults() {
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
	if c.ReapInterval <= 0 {
		c.ReapInterval = axDefaultReapInterval
	}
	if c.OrphanTTL == 0 {
		c.OrphanTTL = axDefaultOrphanTTL
	}
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
	if c.Now == nil {
		c.Now = time.Now
	}
}

// AXProfileRunner runs AgentProfile tasks inside ephemeral AX tasks over atenet-router.
type AXProfileRunner struct {
	cfg        AXProfileRunnerConfig
	client     *axexec.Client
	ownsClient bool

	gatewayMu       sync.Mutex
	gatewaysEnsured map[string]bool

	reaperCancel context.CancelFunc
	reaperWG     sync.WaitGroup
}

// NewAXProfileRunner creates an AXProfileRunner and starts its background orphan reaper.
func NewAXProfileRunner(cfg AXProfileRunnerConfig) (*AXProfileRunner, error) {
	cfg.applyDefaults()
	runner := &AXProfileRunner{
		cfg:             cfg,
		gatewaysEnsured: make(map[string]bool),
	}
	if cfg.Client != nil {
		runner.client = cfg.Client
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
		runner.client = client
		runner.ownsClient = true
	}

	if cfg.OrphanTTL > 0 {
		reaperCtx, cancel := context.WithCancel(context.Background())
		runner.reaperCancel = cancel
		runner.reaperWG.Add(1)
		go func() {
			defer runner.reaperWG.Done()
			runner.client.RunReaper(reaperCtx, cfg.ReapInterval, runner.reapFilter())
		}()
	}
	return runner, nil
}

// Close stops the background reaper and closes owned gRPC connections.
func (r *AXProfileRunner) Close() error {
	if r.reaperCancel != nil {
		r.reaperCancel()
		r.reaperWG.Wait()
	}
	if r.ownsClient && r.client != nil {
		return r.client.Close()
	}
	return nil
}

func (r *AXProfileRunner) reapFilter() axexec.ReapFilter {
	return axexec.ReapFilter{
		Atespace:     r.cfg.Atespace,
		ManagedBy:    axDispatcherManagedByValue,
		TTL:          r.cfg.OrphanTTL,
		AllowedModes: []string{axexec.TaskModeEphemeral},
	}
}

func (r *AXProfileRunner) inferenceGatewayURL() string {
	if u := strings.TrimSpace(r.cfg.GeminiBaseURL); u != "" {
		return u
	}
	return fmt.Sprintf("http://inference-gateway.%s.svc.cluster.local", r.cfg.PodNamespace)
}

func (r *AXProfileRunner) kubeProxyURL() string {
	if u := strings.TrimSpace(r.cfg.KubeProxyURL); u != "" {
		return u
	}
	return fmt.Sprintf("https://%s-kube-proxy.%s.svc:8443", r.cfg.PlatformAgentName, r.cfg.PodNamespace)
}

func (r *AXProfileRunner) credentialProxyURL() string {
	if u := strings.TrimSpace(r.cfg.CredentialProxyURL); u != "" {
		return u
	}
	return fmt.Sprintf("https://%s-credential-proxy.%s.svc:%d", r.cfg.PlatformAgentName, r.cfg.PodNamespace, axCredentialProxyTLSPort)
}

func (r *AXProfileRunner) buildAgentGateway(atespace string) *axv1alpha1.Gateway {
	ns := r.cfg.PodNamespace
	agentName := r.cfg.PlatformAgentName
	kubeProxySvc := agentName + "-kube-proxy"
	credProxySvc := agentName + "-credential-proxy"
	inferenceRule := &ateapipb.HttpRule{
		Hostnames: []string{
			"inference-gateway." + ns + ".svc.cluster.local",
			"inference-gateway." + ns + ".svc",
		},
		Ports: &ateapipb.Ports{Numbers: []int32{80}},
	}
	if credURI := strings.TrimSpace(r.cfg.InferenceCredentialURI); credURI != "" {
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
			Name:     r.cfg.AgentGatewayName,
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
									Audiences:         []string{r.kubeProxyURL()},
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

func (r *AXProfileRunner) ensureGateway(ctx context.Context, atespace string) error {
	r.gatewayMu.Lock()
	defer r.gatewayMu.Unlock()
	if r.gatewaysEnsured[atespace] {
		return nil
	}
	desired := r.buildAgentGateway(atespace)
	if strings.TrimSpace(desired.GetMetadata().GetName()) != "" {
		if err := r.client.EnsureGateway(ctx, desired); err != nil {
			return err
		}
	}
	r.gatewaysEnsured[atespace] = true
	return nil
}

func (r *AXProfileRunner) buildTaskResources() *axv1alpha1.ResourcesSpec {
	cpu := strings.TrimSpace(r.cfg.TaskCPU)
	mem := strings.TrimSpace(r.cfg.TaskMemory)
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

func (r *AXProfileRunner) createEphemeralTask(ctx context.Context, atespace, axTaskName string, labels map[string]string) (*axv1alpha1.Task, error) {
	env := []*axv1alpha1.EnvVar{
		{Name: "GOOGLE_GEMINI_BASE_URL", Value: r.inferenceGatewayURL()},
		{Name: "KUBE_PROXY_URL", Value: r.kubeProxyURL()},
		{Name: "KUBE_PROXY_CA_FILE", Value: axEgressCAPath},
		{Name: "CREDENTIAL_PROXY_URL", Value: r.credentialProxyURL()},
		{Name: "CREDENTIAL_PROXY_CA_FILE", Value: axEgressCAPath},
		{Name: "CREDENTIAL_PROXY_TOKEN_FILE", Value: axTokenFile},
		{Name: "SSL_CERT_FILE", Value: axEgressCAPath},
		{Name: "HOME", Value: "/home/agent"},
	}
	spec := &axv1alpha1.TaskSpec{
		Debug: true,
		Profile: &axv1alpha1.Profile{
			Image:     strings.TrimSpace(r.cfg.AgentImage),
			Resources: r.buildTaskResources(),
		},
		Env: env,
	}
	if gw := strings.TrimSpace(r.cfg.AgentGatewayName); gw != "" {
		spec.Gateway = &axv1alpha1.GatewayRef{Name: gw}
		stamped := make(map[string]string, len(labels)+1)
		for k, v := range labels {
			stamped[k] = v
		}
		stamped[axexec.LabelGatewayHash] = axexec.GatewaySpecHash(r.buildAgentGateway(atespace).GetSpec())
		labels = stamped
	}
	return r.client.CreateOrGetTask(ctx, atespace, axTaskName, labels, spec)
}

func (r *AXProfileRunner) axToolPolicy() (coreagentwire.Policy, error) {
	grant, err := (toolgrant.Policy{
		ReadFiles: true,
		Shell:     true,
	}).CoreAgent(r.cfg.Workdir)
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

// Execute runs req inside a fresh ephemeral AX task, publishes A2A task events
// to NATS TASKS, brackets execution with an axgrants turn grant, and deletes
// the ephemeral AX task on return.
func (r *AXProfileRunner) Execute(ctx context.Context, req AXTaskRequest) error {
	var exec *lib.TaskExecution
	if r.cfg.Bus != nil && req.Envelope != nil {
		var err error
		exec, err = r.cfg.Bus.NewTaskExecution(req.Envelope, lib.Party{Session: selfSession, AgentType: selfAgentType}, req.Profile)
		if err != nil {
			return fmt.Errorf("build task execution for %s/%s: %w", req.Profile, req.TaskID, err)
		}
		if err := exec.PublishStatus(ctx, lib.StateWorking, false); err != nil {
			return fmt.Errorf("publish working status for %s/%s: %w", req.Profile, req.TaskID, err)
		}
	}

	publishTerminal := func(state lib.TaskState, detail string) {
		if exec == nil {
			return
		}
		pubCtx, cancel := context.WithTimeout(context.Background(), axEventPublishTimeout)
		defer cancel()
		var err error
		if detail != "" {
			err = publishStatusWithText(pubCtx, r.cfg.Bus, req.Profile, req.Envelope, state, true, detail)
		} else {
			err = exec.PublishStatus(pubCtx, state, true)
		}
		if err != nil && r.cfg.Logger != nil {
			r.cfg.Logger.Warn("failed to publish AX task terminal event",
				"profile", req.Profile, "task", req.TaskID, "state", state, "err", err)
		}
	}

	baseTask := "profile-" + req.Profile
	axTaskName, err := axexec.EphemeralTaskName(baseTask)
	if err != nil {
		publishTerminal(lib.StateFailed, err.Error())
		return err
	}

	atespace := r.cfg.Atespace
	labels := map[string]string{
		axexec.LabelManagedBy: axDispatcherManagedByValue,
		axexec.LabelTaskMode:  axexec.TaskModeEphemeral,
		axexec.LabelBaseTask:  baseTask,
		axLabelProfile:        req.Profile,
		axLabelTaskID:         req.TaskID,
	}

	if err := r.ensureGateway(ctx, atespace); err != nil {
		publishTerminal(terminalStateForErr(ctx, err), err.Error())
		return err
	}

	taskLock := r.client.AcquireTurn(atespace, axTaskName)
	defer r.client.ReleaseTurnAndDelete(atespace, axTaskName, taskLock)

	createFn := func(createCtx context.Context, createAtespace, createTaskName string) (*axv1alpha1.Task, error) {
		return r.createEphemeralTask(createCtx, createAtespace, createTaskName, labels)
	}
	actor, actorUID, err := r.client.EnsureAndResumeTask(ctx, atespace, axTaskName, taskLock, createFn)
	if err != nil {
		publishTerminal(terminalStateForErr(ctx, err), err.Error())
		return err
	}

	policy, err := r.axToolPolicy()
	if err != nil {
		publishTerminal(lib.StateFailed, err.Error())
		return err
	}
	envelopeBytes, err := json.Marshal(coreagentwire.Envelope{
		Message: req.Prompt,
		Session: req.TaskID,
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
	if r.cfg.GrantKV != nil || r.cfg.RequireGrants {
		expiresAt := req.Deadline
		if expiresAt.IsZero() {
			expiresAt = r.cfg.Now().Add(time.Hour)
		}
		grantOpts = &axexec.GrantOptions{
			KV:       r.cfg.GrantKV,
			Required: true,
			Grant: axgrants.Grant{
				ActorUID:      actorUID,
				TaskName:      axTaskName,
				Atespace:      atespace,
				TargetCluster: req.TargetCluster,
				Namespace:     req.TargetNamespace,
				Profile:       req.Profile,
				ExpiresAt:     expiresAt,
			},
		}
	}

	res, err := r.client.RunProcess(ctx, atespace, actor, axexec.ProcessSpec{
		Command: []string{
			axCoreAgentBinary,
			"--model", r.cfg.Model,
			"--persona-dir", r.cfg.PersonaDir,
			"--persona-required",
		},
		Cwd:   r.cfg.Workdir,
		Env:   map[string]string{"A2A_PROFILE": req.Profile, "A2A_TASK_ID": req.TaskID},
		Stdin: envelopeBytes,
	}, grantOpts)
	if err != nil {
		publishTerminal(terminalStateForErr(ctx, err), err.Error())
		return err
	}

	decoded, err := decodeAXCoreAgentOutput(res.Stdout)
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

	answer := decoded.result.Text
	if exec != nil {
		pubCtx, cancel := context.WithTimeout(context.Background(), axEventPublishTimeout)
		defer cancel()
		if answer != "" {
			if err := exec.PublishArtifact(pubCtx, lib.Artifact{
				ArtifactID: "artifact-" + req.TaskID + "-result",
				Name:       lib.ArtifactResult,
				Parts:      []lib.Part{{Kind: "text", Text: answer}},
			}); err != nil {
				publishTerminal(lib.StateFailed, err.Error())
				return fmt.Errorf("publish result artifact for %s/%s: %w", req.Profile, req.TaskID, err)
			}
		}
		if err := exec.PublishStatus(pubCtx, lib.StateCompleted, true); err != nil {
			return fmt.Errorf("publish completed status for %s/%s: %w", req.Profile, req.TaskID, err)
		}
	}
	return nil
}

func terminalStateForErr(ctx context.Context, err error) lib.TaskState {
	if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
		return lib.StateCanceled
	}
	return lib.StateFailed
}

func publishStatusWithText(ctx context.Context, bus *lib.Client, profile string, origin *lib.Envelope, state lib.TaskState, final bool, text string) error {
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
		lib.Party{Session: selfSession, AgentType: selfAgentType},
		origin.TaskID,
		origin.ContextID,
		origin.CorrelationID,
		payload,
	)
	if err != nil {
		return err
	}
	return bus.Publish(ctx, lib.TaskEventsSubject(profile, origin.TaskID), env)
}

type decodedAXCoreAgentTurn struct {
	sawResult bool
	result    coreagentwire.Event
}

func decodeAXCoreAgentOutput(stdout []byte) (decodedAXCoreAgentTurn, error) {
	reader := bufio.NewReaderSize(bytes.NewReader(stdout), 64<<10)
	var (
		out    decodedAXCoreAgentTurn
		inited bool
		ended  bool
	)
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return decodedAXCoreAgentTurn{}, fmt.Errorf("read core-agent-harness output: %w", err)
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > coreagentwire.MaxEnvelopeBytes {
			return decodedAXCoreAgentTurn{}, fmt.Errorf("core-agent-harness output line exceeds %d bytes", coreagentwire.MaxEnvelopeBytes)
		}
		if len(trimmed) > 0 {
			var ev coreagentwire.Event
			if uErr := json.Unmarshal(trimmed, &ev); uErr != nil {
				return decodedAXCoreAgentTurn{}, fmt.Errorf("decode core-agent-harness event: %w", uErr)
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
			case inited && !ended && ev.Type == coreagentwire.TypeResult:
				ended = true
				out.sawResult = true
				out.result = ev
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}
	return out, nil
}

func promptFromEnvelope(env *lib.Envelope) string {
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

// UseAXRunner sets the ProfileAXRunner used to run admitted AgentProfile tasks
// inside ephemeral AX tasks. Call before Run.
func (d *Dispatcher) UseAXRunner(r ProfileAXRunner) { d.axRunner = r }

// runAX executes an admitted task through d.axRunner instead of a warm pool or Job.
func (d *Dispatcher) runAX(ctx context.Context, log *slog.Logger, del lib.Delivery, snap lib.DispatchConfig, prof lib.DispatchProfile, h *holding) {
	hk := h.key()
	d.mu.Lock()
	h.stopc = make(chan struct{}, 1)
	stopped := h.stopRequested
	tierEnded := h.tierEnded
	if !stopped && !tierEnded {
		h.pod = axLeasePod
		h.confirmed = true
	}
	d.mu.Unlock()

	if stopped {
		d.stopQueued(ctx, log, del, hk)
		d.release(h, ctx.Err() == nil)
		return
	}
	if tierEnded {
		d.endUnstarted(ctx, log, del, hk, lib.StateCanceled,
			&refusal{ReasonTierEnded, fmt.Sprintf("an administrator ended tier %s's drain on profile %s", h.tier, h.profile)})
		d.release(h, ctx.Err() == nil)
		return
	}

	now := d.now()
	h.lease, h.renew = seconds(snap.LeaseSeconds), seconds(snap.RenewSeconds)
	deadline := now.Add(seconds(prof.ActiveDeadlineSeconds))
	key := lib.ProfileLeaseKey(h.profile, h.tier, axLeasePod, h.taskID)
	rec := lib.LeaseRecord{
		TaskID:       h.taskID,
		Pod:          axLeasePod,
		Kind:         h.kind,
		ConfirmedAt:  now,
		RenewedAt:    now,
		ExpiresAt:    now.Add(h.lease),
		Deadline:     deadline,
		LeaseSeconds: snap.LeaseSeconds,
		RenewSeconds: snap.RenewSeconds,
	}
	if err := d.putLease(ctx, key, rec); err != nil {
		d.noteWaiting(hk, del.Received(), waitHandOffFailed)
		log.Warn("record AX task lease; the submission stays queued", "err", err)
		d.release(h, false)
		if ctx.Err() == nil {
			_ = del.Nak(d.cfg.RetryDelay)
		}
		return
	}

	d.clearWaiting(hk)
	d.mu.Lock()
	d.lastAdmit[lib.ProfileDurableName(h.profile, h.tier, h.kind)] = now
	d.mu.Unlock()

	var targetCluster string
	targetNamespace := snap.Namespace
	if h.cluster != nil {
		targetCluster = fmt.Sprintf("gke_%s_%s_%s", h.cluster.Project, h.cluster.Location, h.cluster.Cluster)
		targetNamespace = ""
	}
	req := AXTaskRequest{
		Profile:         h.profile,
		Tier:            h.tier,
		Kind:            h.kind,
		TaskID:          h.taskID,
		ContextID:       del.Envelope().ContextID,
		CorrelationID:   del.Envelope().CorrelationID,
		Prompt:          promptFromEnvelope(del.Envelope()),
		TargetCluster:   targetCluster,
		TargetNamespace: targetNamespace,
		Deadline:        deadline,
		Envelope:        del.Envelope(),
	}

	taskCtx, taskCancel := context.WithDeadline(ctx, deadline)
	defer taskCancel()

	stopDone := make(chan struct{})
	go func() {
		select {
		case <-h.stopc:
			taskCancel()
		case <-stopDone:
		}
	}()
	if d.stopRequestedOn(h) || d.tierEndedOn(h) {
		taskCancel()
	}

	execErr := d.axRunner.Execute(taskCtx, req)
	close(stopDone)

	if execErr != nil {
		log.Warn("AX task finished with error", "err", execErr)
	} else {
		log.Info("AX task finished")
		if !d.stopRequestedOn(h) {
			d.breakers.finished(h.profile, h.tier, h.probe)
		}
	}

	if ctx.Err() != nil && !d.stopRequestedOn(h) && !d.tierEndedOn(h) {
		d.release(h, false)
		return
	}
	d.settle(ctx, log, del, h, key, rec)
}
