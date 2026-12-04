package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	ateenvv1alpha "github.com/agent-substrate/env/proto/ateenv/v1alpha"
	axv1alpha1 "github.com/google/ax/pkg/apis/v1alpha1"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/gke-labs/kube-agents/a2a/axexec"
	"github.com/gke-labs/kube-agents/a2a/axgrants"
	"github.com/gke-labs/kube-agents/a2a/lib"
	"github.com/gke-labs/kube-agents/a2a/lib/coreagentwire"
)

type fakeDispatchAXServer struct {
	axv1alpha1.UnimplementedAXServer

	mu          sync.Mutex
	tasks       map[string]*axv1alpha1.Task
	gateways    map[string]*axv1alpha1.Gateway
	created     []*axv1alpha1.Task
	resumeCalls []string
	deleteCalls []string
}

func newFakeDispatchAXServer() *fakeDispatchAXServer {
	return &fakeDispatchAXServer{
		tasks:    make(map[string]*axv1alpha1.Task),
		gateways: make(map[string]*axv1alpha1.Gateway),
	}
}

func (s *fakeDispatchAXServer) GetGateway(_ context.Context, req *axv1alpha1.GetGatewayRequest) (*axv1alpha1.Gateway, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := req.GetAtespace() + "/" + req.GetName()
	gw, ok := s.gateways[key]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "gateway %s not found", key)
	}
	return proto.Clone(gw).(*axv1alpha1.Gateway), nil
}

func (s *fakeDispatchAXServer) CreateGateway(_ context.Context, req *axv1alpha1.CreateGatewayRequest) (*axv1alpha1.Gateway, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	in := req.GetGateway()
	key := in.GetMetadata().GetAtespace() + "/" + in.GetMetadata().GetName()
	s.gateways[key] = proto.Clone(in).(*axv1alpha1.Gateway)
	return proto.Clone(in).(*axv1alpha1.Gateway), nil
}

func (s *fakeDispatchAXServer) GetTask(_ context.Context, req *axv1alpha1.GetTaskRequest) (*axv1alpha1.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := req.GetAtespace() + "/" + req.GetName()
	t, ok := s.tasks[key]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "task %s not found", key)
	}
	return proto.Clone(t).(*axv1alpha1.Task), nil
}

func (s *fakeDispatchAXServer) CreateTask(_ context.Context, req *axv1alpha1.CreateTaskRequest) (*axv1alpha1.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	in := req.GetTask()
	key := in.GetMetadata().GetAtespace() + "/" + in.GetMetadata().GetName()
	stored := proto.Clone(in).(*axv1alpha1.Task)
	if stored.Status == nil {
		stored.Status = &axv1alpha1.TaskStatus{}
	}
	stored.Status.State = axv1alpha1.TaskState_TASK_STATE_SUSPENDED
	stored.Status.Actor = stored.GetMetadata().GetName()
	stored.Status.ActorUid = "uid-" + stored.GetMetadata().GetName()
	s.tasks[key] = stored
	s.created = append(s.created, proto.Clone(stored).(*axv1alpha1.Task))
	return proto.Clone(stored).(*axv1alpha1.Task), nil
}

func (s *fakeDispatchAXServer) ResumeTask(_ context.Context, req *axv1alpha1.ResumeTaskRequest) (*axv1alpha1.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := req.GetAtespace() + "/" + req.GetName()
	t, ok := s.tasks[key]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "task %s not found", key)
	}
	s.resumeCalls = append(s.resumeCalls, key)
	t.Status.State = axv1alpha1.TaskState_TASK_STATE_RUNNING
	t.Status.Conditions = []*axv1alpha1.Condition{
		{Type: axv1alpha1.ConditionReady, Status: "True"},
		{Type: axv1alpha1.ConditionWorkspaceReady, Status: "True"},
	}
	return proto.Clone(t).(*axv1alpha1.Task), nil
}

func (s *fakeDispatchAXServer) DeleteTask(_ context.Context, req *axv1alpha1.DeleteTaskRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := req.GetAtespace() + "/" + req.GetName()
	s.deleteCalls = append(s.deleteCalls, key)
	delete(s.tasks, key)
	return &emptypb.Empty{}, nil
}

func (s *fakeDispatchAXServer) ListTasks(_ context.Context, req *axv1alpha1.ListTasksRequest) (*axv1alpha1.ListTasksResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*axv1alpha1.Task
	for _, t := range s.tasks {
		if t.GetMetadata().GetAtespace() == req.GetAtespace() {
			out = append(out, proto.Clone(t).(*axv1alpha1.Task))
		}
	}
	return &axv1alpha1.ListTasksResponse{Tasks: out}, nil
}

type fakeDispatchProcessServer struct {
	ateenvv1alpha.UnimplementedProcessServiceServer

	mu         sync.Mutex
	onStart    func(req *ateenvv1alpha.StartProcessRequest)
	stdout     []byte
	exitCode   int32
	blockUntil chan struct{}
	started    chan struct{}
	stdinData  []byte
	signals    []ateenvv1alpha.Signal
}

func (s *fakeDispatchProcessServer) StartProcess(_ context.Context, req *ateenvv1alpha.StartProcessRequest) (*ateenvv1alpha.Process, error) {
	if s.onStart != nil {
		s.onStart(req)
	}
	if s.started != nil {
		select {
		case <-s.started:
		default:
			close(s.started)
		}
	}
	return &ateenvv1alpha.Process{
		ProcessId: "proc-1",
		State:     ateenvv1alpha.ProcessState_PROCESS_STATE_RUNNING,
	}, nil
}

func (s *fakeDispatchProcessServer) WriteProcessInput(stream ateenvv1alpha.ProcessService_WriteProcessInputServer) error {
	var buf []byte
	for {
		req, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		buf = append(buf, req.GetData()...)
	}
	s.mu.Lock()
	s.stdinData = buf
	s.mu.Unlock()
	return stream.SendAndClose(&ateenvv1alpha.WriteProcessInputResponse{})
}

func (s *fakeDispatchProcessServer) StreamProcessOutput(_ *ateenvv1alpha.StreamProcessOutputRequest, stream ateenvv1alpha.ProcessService_StreamProcessOutputServer) error {
	if s.blockUntil != nil {
		select {
		case <-s.blockUntil:
		case <-stream.Context().Done():
			return stream.Context().Err()
		}
	}
	s.mu.Lock()
	out := append([]byte(nil), s.stdout...)
	code := s.exitCode
	s.mu.Unlock()
	if len(out) > 0 {
		if err := stream.Send(&ateenvv1alpha.ProcessOutput{
			Output: &ateenvv1alpha.ProcessOutput_Stdout{Stdout: out},
		}); err != nil {
			return err
		}
	}
	return stream.Send(&ateenvv1alpha.ProcessOutput{
		Output: &ateenvv1alpha.ProcessOutput_Exit{Exit: &ateenvv1alpha.Process{
			ProcessId: "proc-1",
			State:     ateenvv1alpha.ProcessState_PROCESS_STATE_EXITED,
			ExitCode:  code,
		}},
	})
}

func (s *fakeDispatchProcessServer) SignalProcess(_ context.Context, req *ateenvv1alpha.SignalProcessRequest) (*ateenvv1alpha.Process, error) {
	s.mu.Lock()
	s.signals = append(s.signals, req.GetSignal())
	block := s.blockUntil
	s.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		default:
			close(block)
		}
	}
	return &ateenvv1alpha.Process{ProcessId: req.GetProcessId(), State: ateenvv1alpha.ProcessState_PROCESS_STATE_EXITED}, nil
}

func startFakeAXServices(t *testing.T, axSrv *fakeDispatchAXServer, procSrv *fakeDispatchProcessServer) (string, string) {
	t.Helper()
	axLis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ax: %v", err)
	}
	axGRPC := grpc.NewServer()
	axv1alpha1.RegisterAXServer(axGRPC, axSrv)
	go func() { _ = axGRPC.Serve(axLis) }()
	t.Cleanup(axGRPC.Stop)

	procLis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen proc: %v", err)
	}
	procGRPC := grpc.NewServer()
	ateenvv1alpha.RegisterProcessServiceServer(procGRPC, procSrv)
	go func() { _ = procGRPC.Serve(procLis) }()
	t.Cleanup(procGRPC.Stop)

	return axLis.Addr().String(), procLis.Addr().String()
}

func mustCreateRuntimeStateKV(t *testing.T, b *bus) jetstream.KeyValue {
	t.Helper()
	kv, err := b.js.CreateKeyValue(b.ctx, jetstream.KeyValueConfig{
		Bucket:  axgrants.DefaultKVBucket,
		History: 1,
	})
	if err != nil {
		t.Fatalf("create runtime-state KV: %v", err)
	}
	return kv
}

func TestAXProfileRunnerSuccess(t *testing.T) {
	b := newBus(t)
	grantKV := mustCreateRuntimeStateKV(t, b)
	b.ensure("cluster-audit", 10, 5*time.Second, "read")

	var (
		mu             sync.Mutex
		observedGrant  axgrants.Grant
		grantSeenInRun bool
		events         []string
		resultText     string
	)
	if _, err := b.admin.Subscribe("a2a.tasks.cluster-audit.*.events", func(m *nats.Msg) {
		env, err := lib.ParseEnvelope(m.Data)
		if err != nil {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch env.Kind {
		case lib.KindStatusUpdate:
			var su lib.StatusUpdate
			if json.Unmarshal(env.Payload, &su) == nil {
				events = append(events, string(su.Status.State))
			}
		case lib.KindArtifactUpdate:
			var au lib.ArtifactUpdate
			if json.Unmarshal(env.Payload, &au) == nil {
				events = append(events, "artifact:"+au.Artifact.Name)
				if len(au.Artifact.Parts) > 0 {
					resultText = au.Artifact.Parts[0].Text
				}
			}
		}
	}); err != nil {
		t.Fatalf("subscribe events: %v", err)
	}
	_ = b.admin.Flush()

	axSrv := newFakeDispatchAXServer()
	procSrv := &fakeDispatchProcessServer{
		stdout: []byte(`{"type":"init"}` + "\n" + `{"type":"result","text":"cluster healthy"}` + "\n"),
		onStart: func(*ateenvv1alpha.StartProcessRequest) {
			axSrv.mu.Lock()
			var uid string
			for _, task := range axSrv.created {
				uid = task.GetStatus().GetActorUid()
			}
			axSrv.mu.Unlock()
			key, err := axgrants.Key(uid)
			if err != nil {
				return
			}
			entry, err := grantKV.Get(b.ctx, key)
			if err != nil {
				return
			}
			var g axgrants.Grant
			if json.Unmarshal(entry.Value(), &g) == nil {
				mu.Lock()
				observedGrant = g
				grantSeenInRun = true
				mu.Unlock()
			}
		},
	}
	axAddr, procAddr := startFakeAXServices(t, axSrv, procSrv)

	dispBus := b.connect("dispatcher")
	runner, err := NewAXProfileRunner(AXProfileRunnerConfig{
		AXServerAddr: axAddr,
		RouterAddr:   procAddr,
		Insecure:     true,
		Atespace:     "prod-space",
		AgentImage:   "example.com/ax-kube-agent:test",
		Bus:          dispBus,
		GrantKV:      grantKV,
		OrphanTTL:    -1,
		Logger:       quietLog(),
	})
	if err != nil {
		t.Fatalf("NewAXProfileRunner: %v", err)
	}
	t.Cleanup(func() { _ = runner.Close() })

	ti := oneProfile("cluster-audit", 2)
	cfg := testConfig()
	cfg.AXRunner = runner
	d, err := New(cfg, dispBus, ti.src, ti.pool, &fakeVerifier{}, quietLog())
	if err != nil {
		t.Fatalf("dispatch.New: %v", err)
	}
	runCtx, runCancel := context.WithCancel(b.ctx)
	runDone := make(chan error, 1)
	go func() { runDone <- d.Run(runCtx) }()
	t.Cleanup(func() {
		runCancel()
		<-runDone
	})
	waitFor(t, 5*time.Second, "dispatcher ready", func() bool { ok, _ := d.Ready(); return ok })

	b.submitWith("cluster-audit", "read", lib.SubmitKindTop, "t-ax-ok", "cap-ok", map[string]string{
		"project":  "proj-1",
		"location": "us-central1",
		"cluster":  "prod-1",
	})

	term := b.waitTerminal("t-ax-ok", 10*time.Second)
	if term.state != lib.StateCompleted {
		t.Fatalf("terminal state = %q, want %q (text=%q)", term.state, lib.StateCompleted, term.text)
	}
	if term.class != lib.TaskClassEvents {
		t.Fatalf("terminal class = %q, want %q", term.class, lib.TaskClassEvents)
	}

	// Wait for settlement (tombstone written and DeleteTask called).
	waitFor(t, 5*time.Second, "tombstone written", func() bool { return len(b.tombstones()) == 1 })
	waitFor(t, 5*time.Second, "DeleteTask called", func() bool {
		axSrv.mu.Lock()
		defer axSrv.mu.Unlock()
		return len(axSrv.deleteCalls) == 1
	})

	axSrv.mu.Lock()
	if len(axSrv.created) != 1 {
		t.Fatalf("CreateTask count = %d, want 1", len(axSrv.created))
	}
	created := axSrv.created[0]
	resumeCount := len(axSrv.resumeCalls)
	axSrv.mu.Unlock()

	if resumeCount != 1 {
		t.Fatalf("ResumeTask count = %d, want 1", resumeCount)
	}
	labels := created.GetMetadata().GetLabels()
	if labels[axexec.LabelManagedBy] != axDispatcherManagedByValue ||
		labels[axexec.LabelTaskMode] != axexec.TaskModeEphemeral ||
		labels[axLabelProfile] != "cluster-audit" ||
		labels[axLabelTaskID] != "t-ax-ok" {
		t.Fatalf("unexpected AX task labels: %+v", labels)
	}

	mu.Lock()
	seenGrant := grantSeenInRun
	g := observedGrant
	gotEvents := slices.Clone(events)
	gotResult := resultText
	mu.Unlock()

	if !seenGrant {
		t.Fatal("expected ax-grant.<actorUID> to be present in runtime-state KV during StartProcess")
	}
	wantCluster := "project/proj-1/location/us-central1/cluster/prod-1"
	if g.TargetCluster != wantCluster || g.Namespace != "kube-agents" || g.Profile != "cluster-audit" || g.ActorUID != created.GetStatus().GetActorUid() {
		t.Fatalf("unexpected grant during execution: %+v", g)
	}

	// Verify grant was deleted after execution.
	grantKey, _ := axgrants.Key(created.GetStatus().GetActorUid())
	if _, err := grantKV.Get(b.ctx, grantKey); !errors.Is(err, jetstream.ErrKeyNotFound) {
		t.Fatalf("expected grant %s to be deleted after completion, got err=%v", grantKey, err)
	}

	// Verify stdin carried coreagentwire.Envelope.
	procSrv.mu.Lock()
	stdinCopy := append([]byte(nil), procSrv.stdinData...)
	procSrv.mu.Unlock()
	var wireEnv coreagentwire.Envelope
	if err := json.Unmarshal(stdinCopy, &wireEnv); err != nil {
		t.Fatalf("unmarshal stdin envelope: %v", err)
	}
	if wireEnv.Message != "do the thing" || len(wireEnv.Policy.Tools) == 0 {
		t.Fatalf("unexpected stdin envelope: %+v", wireEnv)
	}

	wantOrder := []string{string(lib.StateWorking), "artifact:" + lib.ArtifactResult, string(lib.StateCompleted)}
	if !slices.Equal(gotEvents, wantOrder) {
		t.Fatalf("TASKS events = %v, want %v", gotEvents, wantOrder)
	}
	if gotResult != "cluster healthy" {
		t.Fatalf("result artifact text = %q, want %q", gotResult, "cluster healthy")
	}
}

func TestAXProfileRunnerFailure(t *testing.T) {
	b := newBus(t)
	grantKV := mustCreateRuntimeStateKV(t, b)
	b.ensure("cluster-audit", 10, 5*time.Second, "read")

	axSrv := newFakeDispatchAXServer()
	procSrv := &fakeDispatchProcessServer{
		stdout:   []byte(`{"type":"init"}` + "\n" + `{"type":"result","failed":true,"error":"tool failed"}` + "\n"),
		exitCode: 1,
	}
	axAddr, procAddr := startFakeAXServices(t, axSrv, procSrv)

	dispBus := b.connect("dispatcher")
	runner, err := NewAXProfileRunner(AXProfileRunnerConfig{
		AXServerAddr: axAddr,
		RouterAddr:   procAddr,
		Insecure:     true,
		Atespace:     "default",
		Bus:          dispBus,
		GrantKV:      grantKV,
		OrphanTTL:    -1,
		Logger:       quietLog(),
	})
	if err != nil {
		t.Fatalf("NewAXProfileRunner: %v", err)
	}
	t.Cleanup(func() { _ = runner.Close() })

	ti := oneProfile("cluster-audit", 2)
	cfg := testConfig()
	cfg.AXRunner = runner
	d, err := New(cfg, dispBus, ti.src, ti.pool, &fakeVerifier{}, quietLog())
	if err != nil {
		t.Fatalf("dispatch.New: %v", err)
	}
	runCtx, runCancel := context.WithCancel(b.ctx)
	runDone := make(chan error, 1)
	go func() { runDone <- d.Run(runCtx) }()
	t.Cleanup(func() {
		runCancel()
		<-runDone
	})
	waitFor(t, 5*time.Second, "dispatcher ready", func() bool { ok, _ := d.Ready(); return ok })

	b.submit("cluster-audit", "read", lib.SubmitKindTop, "t-ax-fail")

	term := b.waitTerminal("t-ax-fail", 10*time.Second)
	if term.state != lib.StateFailed {
		t.Fatalf("terminal state = %q, want %q", term.state, lib.StateFailed)
	}
	if !strings.Contains(term.text, "tool failed") {
		t.Fatalf("terminal text = %q, want substring %q", term.text, "tool failed")
	}

	waitFor(t, 5*time.Second, "DeleteTask called", func() bool {
		axSrv.mu.Lock()
		defer axSrv.mu.Unlock()
		return len(axSrv.deleteCalls) == 1
	})
	axSrv.mu.Lock()
	uid := axSrv.created[0].GetStatus().GetActorUid()
	axSrv.mu.Unlock()
	grantKey, _ := axgrants.Key(uid)
	if _, err := grantKV.Get(b.ctx, grantKey); !errors.Is(err, jetstream.ErrKeyNotFound) {
		t.Fatalf("expected grant %s deleted on failure, got err=%v", grantKey, err)
	}
	waitFor(t, 5*time.Second, "tombstone written", func() bool { return len(b.tombstones()) == 1 })
}

func TestAXProfileRunnerStopCancellation(t *testing.T) {
	b := newBus(t)
	grantKV := mustCreateRuntimeStateKV(t, b)
	if _, err := b.js.CreateOrUpdateStream(b.ctx, jetstream.StreamConfig{
		Name:      lib.DispatchStopStream,
		Subjects:  []string{lib.DispatchStopPrefix + ">"},
		Retention: jetstream.LimitsPolicy,
		MaxAge:    time.Hour,
	}); err != nil {
		t.Fatalf("create DISPATCH_STOPS stream: %v", err)
	}
	b.ensure("cluster-audit", 10, 5*time.Second, "read")

	axSrv := newFakeDispatchAXServer()
	procSrv := &fakeDispatchProcessServer{
		blockUntil: make(chan struct{}),
		started:    make(chan struct{}),
	}
	axAddr, procAddr := startFakeAXServices(t, axSrv, procSrv)

	dispBus := b.connect("dispatcher")
	runner, err := NewAXProfileRunner(AXProfileRunnerConfig{
		AXServerAddr: axAddr,
		RouterAddr:   procAddr,
		Insecure:     true,
		Atespace:     "default",
		Bus:          dispBus,
		GrantKV:      grantKV,
		OrphanTTL:    -1,
		Logger:       quietLog(),
	})
	if err != nil {
		t.Fatalf("NewAXProfileRunner: %v", err)
	}
	t.Cleanup(func() { _ = runner.Close() })

	ti := oneProfile("cluster-audit", 2)
	cfg := testConfig()
	cfg.AXRunner = runner
	d, err := New(cfg, dispBus, ti.src, ti.pool, &fakeVerifier{}, quietLog())
	if err != nil {
		t.Fatalf("dispatch.New: %v", err)
	}
	runCtx, runCancel := context.WithCancel(b.ctx)
	runDone := make(chan error, 1)
	go func() { runDone <- d.Run(runCtx) }()
	t.Cleanup(func() {
		runCancel()
		<-runDone
	})
	waitFor(t, 5*time.Second, "dispatcher ready", func() bool { ok, _ := d.Ready(); return ok })

	b.submit("cluster-audit", "read", lib.SubmitKindTop, "t-ax-stop")

	select {
	case <-procSrv.started:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for AX process to start")
	}

	stopBody, err := json.Marshal(lib.DispatchStop{V: 1, TaskID: "t-ax-stop"})
	if err != nil {
		t.Fatalf("marshal stop: %v", err)
	}
	if err := b.admin.Publish(lib.DispatchStopSubject("cluster-audit", "t-ax-stop"), stopBody); err != nil {
		t.Fatalf("publish stop: %v", err)
	}

	term := b.waitTerminal("t-ax-stop", 10*time.Second)
	if term.state != lib.StateCanceled {
		t.Fatalf("terminal state = %q, want %q", term.state, lib.StateCanceled)
	}

	waitFor(t, 5*time.Second, "SIGNAL_TERM sent", func() bool {
		procSrv.mu.Lock()
		defer procSrv.mu.Unlock()
		return slices.Contains(procSrv.signals, ateenvv1alpha.Signal_SIGNAL_TERM)
	})
	waitFor(t, 5*time.Second, "DeleteTask called", func() bool {
		axSrv.mu.Lock()
		defer axSrv.mu.Unlock()
		return len(axSrv.deleteCalls) == 1
	})
	axSrv.mu.Lock()
	uid := axSrv.created[0].GetStatus().GetActorUid()
	axSrv.mu.Unlock()
	grantKey, _ := axgrants.Key(uid)
	if _, err := grantKV.Get(b.ctx, grantKey); !errors.Is(err, jetstream.ErrKeyNotFound) {
		t.Fatalf("expected grant %s deleted on cancel, got err=%v", grantKey, err)
	}
	waitFor(t, 5*time.Second, "tombstone written", func() bool { return len(b.tombstones()) == 1 })
}
