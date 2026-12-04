package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	ateenvv1alpha "github.com/agent-substrate/env/proto/ateenv/v1alpha"
	axv1alpha1 "github.com/google/ax/pkg/apis/v1alpha1"
	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go/jetstream"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/gke-labs/kube-agents/a2a/axexec"
	"github.com/gke-labs/kube-agents/a2a/axgrants"
	"github.com/gke-labs/kube-agents/a2a/lib"
	"github.com/gke-labs/kube-agents/a2a/lib/chatmsg"
	"github.com/gke-labs/kube-agents/a2a/lib/coreagentwire"
)

type fakeSessionAXServer struct {
	axv1alpha1.UnimplementedAXServer

	mu           sync.Mutex
	tasks        map[string]*axv1alpha1.Task
	gateways     map[string]*axv1alpha1.Gateway
	createCalls  []string
	resumeCalls  []string
	suspendCalls []string
	deleteCalls  []string
}

func newFakeSessionAXServer() *fakeSessionAXServer {
	return &fakeSessionAXServer{
		tasks:    make(map[string]*axv1alpha1.Task),
		gateways: make(map[string]*axv1alpha1.Gateway),
	}
}

func (s *fakeSessionAXServer) GetGateway(_ context.Context, req *axv1alpha1.GetGatewayRequest) (*axv1alpha1.Gateway, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := req.GetAtespace() + "/" + req.GetName()
	gw, ok := s.gateways[key]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "gateway %s not found", key)
	}
	return proto.Clone(gw).(*axv1alpha1.Gateway), nil
}

func (s *fakeSessionAXServer) CreateGateway(_ context.Context, req *axv1alpha1.CreateGatewayRequest) (*axv1alpha1.Gateway, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	in := req.GetGateway()
	key := in.GetMetadata().GetAtespace() + "/" + in.GetMetadata().GetName()
	s.gateways[key] = proto.Clone(in).(*axv1alpha1.Gateway)
	return proto.Clone(in).(*axv1alpha1.Gateway), nil
}

func (s *fakeSessionAXServer) UpdateGateway(_ context.Context, req *axv1alpha1.UpdateGatewayRequest) (*axv1alpha1.Gateway, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	in := req.GetGateway()
	key := in.GetMetadata().GetAtespace() + "/" + in.GetMetadata().GetName()
	s.gateways[key] = proto.Clone(in).(*axv1alpha1.Gateway)
	return proto.Clone(in).(*axv1alpha1.Gateway), nil
}

func (s *fakeSessionAXServer) GetTask(_ context.Context, req *axv1alpha1.GetTaskRequest) (*axv1alpha1.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := req.GetAtespace() + "/" + req.GetName()
	t, ok := s.tasks[key]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "task %s not found", key)
	}
	return proto.Clone(t).(*axv1alpha1.Task), nil
}

func (s *fakeSessionAXServer) ListTasks(_ context.Context, req *axv1alpha1.ListTasksRequest) (*axv1alpha1.ListTasksResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prefix := req.GetAtespace() + "/"
	var out []*axv1alpha1.Task
	for k, t := range s.tasks {
		if strings.HasPrefix(k, prefix) {
			out = append(out, proto.Clone(t).(*axv1alpha1.Task))
		}
	}
	return &axv1alpha1.ListTasksResponse{Tasks: out}, nil
}

func (s *fakeSessionAXServer) CreateTask(_ context.Context, req *axv1alpha1.CreateTaskRequest) (*axv1alpha1.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	in := req.GetTask()
	key := in.GetMetadata().GetAtespace() + "/" + in.GetMetadata().GetName()
	if _, exists := s.tasks[key]; exists {
		return nil, status.Errorf(codes.AlreadyExists, "task %s exists", key)
	}
	stored := proto.Clone(in).(*axv1alpha1.Task)
	if stored.Metadata.CreateTime == nil {
		stored.Metadata.CreateTime = timestamppb.Now()
	}
	if stored.Metadata.Uid == "" {
		stored.Metadata.Uid = "task-uid-" + stored.GetMetadata().GetName()
	}
	if stored.Status == nil {
		stored.Status = &axv1alpha1.TaskStatus{}
	}
	stored.Status.State = axv1alpha1.TaskState_TASK_STATE_SUSPENDED
	stored.Status.Actor = stored.GetMetadata().GetName()
	stored.Status.ActorUid = "actor-uid-" + stored.GetMetadata().GetName()
	s.tasks[key] = stored
	s.createCalls = append(s.createCalls, key)
	return proto.Clone(stored).(*axv1alpha1.Task), nil
}

func (s *fakeSessionAXServer) ResumeTask(_ context.Context, req *axv1alpha1.ResumeTaskRequest) (*axv1alpha1.Task, error) {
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

func (s *fakeSessionAXServer) SuspendTask(_ context.Context, req *axv1alpha1.SuspendTaskRequest) (*axv1alpha1.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := req.GetAtespace() + "/" + req.GetName()
	t, ok := s.tasks[key]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "task %s not found", key)
	}
	s.suspendCalls = append(s.suspendCalls, key)
	t.Status.State = axv1alpha1.TaskState_TASK_STATE_SUSPENDED
	return proto.Clone(t).(*axv1alpha1.Task), nil
}

func (s *fakeSessionAXServer) DeleteTask(_ context.Context, req *axv1alpha1.DeleteTaskRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := req.GetAtespace() + "/" + req.GetName()
	s.deleteCalls = append(s.deleteCalls, key)
	delete(s.tasks, key)
	return &emptypb.Empty{}, nil
}

type fakeSessionProcessServer struct {
	ateenvv1alpha.UnimplementedProcessServiceServer

	mu         sync.Mutex
	nextID     int
	stdinByID  map[string][]byte
	onRun      func(procID string, stdin []byte) (stdout []byte, stderr []byte, exitCode int32)
	seenEnvs   []coreagentwire.Envelope
	readyByID  map[string]chan struct{}
}

func newFakeSessionProcessServer(onRun func(procID string, stdin []byte) ([]byte, []byte, int32)) *fakeSessionProcessServer {
	return &fakeSessionProcessServer{
		stdinByID: make(map[string][]byte),
		readyByID: make(map[string]chan struct{}),
		onRun:     onRun,
	}
}

func (p *fakeSessionProcessServer) StartProcess(_ context.Context, _ *ateenvv1alpha.StartProcessRequest) (*ateenvv1alpha.Process, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.nextID++
	id := "proc-" + string(rune('0'+p.nextID))
	p.readyByID[id] = make(chan struct{})
	return &ateenvv1alpha.Process{ProcessId: id, State: ateenvv1alpha.ProcessState_PROCESS_STATE_RUNNING}, nil
}

func (p *fakeSessionProcessServer) WriteProcessInput(stream ateenvv1alpha.ProcessService_WriteProcessInputServer) error {
	var procID string
	var buf bytes.Buffer
	for {
		msg, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if procID == "" {
			procID = msg.GetProcessId()
		}
		buf.Write(msg.GetData())
	}
	p.mu.Lock()
	p.stdinByID[procID] = buf.Bytes()
	var env coreagentwire.Envelope
	if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &env); err == nil {
		p.seenEnvs = append(p.seenEnvs, env)
	}
	ch := p.readyByID[procID]
	p.mu.Unlock()
	if ch != nil {
		close(ch)
	}
	return stream.SendAndClose(&ateenvv1alpha.WriteProcessInputResponse{})
}

func (p *fakeSessionProcessServer) StreamProcessOutput(req *ateenvv1alpha.StreamProcessOutputRequest, stream ateenvv1alpha.ProcessService_StreamProcessOutputServer) error {
	id := req.GetProcessId()
	p.mu.Lock()
	ch := p.readyByID[id]
	p.mu.Unlock()
	if ch != nil {
		<-ch
	}
	p.mu.Lock()
	stdin := p.stdinByID[id]
	onRun := p.onRun
	p.mu.Unlock()

	var stdout, stderr []byte
	var exitCode int32
	if onRun != nil {
		stdout, stderr, exitCode = onRun(id, stdin)
	}
	if len(stdout) > 0 {
		if err := stream.Send(&ateenvv1alpha.ProcessOutput{
			Output: &ateenvv1alpha.ProcessOutput_Stdout{Stdout: stdout},
		}); err != nil {
			return err
		}
	}
	if len(stderr) > 0 {
		if err := stream.Send(&ateenvv1alpha.ProcessOutput{
			Output: &ateenvv1alpha.ProcessOutput_Stderr{Stderr: stderr},
		}); err != nil {
			return err
		}
	}
	return stream.Send(&ateenvv1alpha.ProcessOutput{
		Output: &ateenvv1alpha.ProcessOutput_Exit{
			Exit: &ateenvv1alpha.Process{
				ProcessId: id,
				State:     ateenvv1alpha.ProcessState_PROCESS_STATE_EXITED,
				ExitCode:  exitCode,
			},
		},
	})
}

func startAXSessionTestEnv(
	t *testing.T,
	onRun func(procID string, stdin []byte) ([]byte, []byte, int32),
) (*AXSessionSpawner, *fakeSessionAXServer, *fakeSessionProcessServer, *lib.Client, jetstream.KeyValue) {
	t.Helper()

	ns, err := natsserver.NewServer(&natsserver.Options{
		Host:      "127.0.0.1",
		Port:      -1,
		JetStream: true,
		StoreDir:  t.TempDir(),
		NoLog:     true,
		NoSigs:    true,
	})
	if err != nil {
		t.Fatalf("new nats server: %v", err)
	}
	go ns.Start()
	if !ns.ReadyForConnections(5 * time.Second) {
		t.Fatal("nats server not ready")
	}
	t.Cleanup(ns.Shutdown)

	ctx := context.Background()
	bus, err := lib.Connect(ctx, ns.ClientURL(), lib.WithName("test-ax-session-gateway"))
	if err != nil {
		t.Fatalf("connect bus: %v", err)
	}
	t.Cleanup(bus.Close)

	js, err := jetstream.New(bus.Conn())
	if err != nil {
		t.Fatalf("jetstream.New: %v", err)
	}
	if _, err := js.CreateStream(ctx, jetstream.StreamConfig{
		Name:     axTasksStream,
		Subjects: []string{"a2a.tasks.>"},
	}); err != nil {
		t.Fatalf("create TASKS stream: %v", err)
	}
	kv, err := js.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: axgrants.DefaultKVBucket})
	if err != nil {
		t.Fatalf("create runtime-state KV: %v", err)
	}

	axSrv := newFakeSessionAXServer()
	procSrv := newFakeSessionProcessServer(onRun)

	axLis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ax: %v", err)
	}
	grpcAX := grpc.NewServer()
	axv1alpha1.RegisterAXServer(grpcAX, axSrv)
	go func() { _ = grpcAX.Serve(axLis) }()
	t.Cleanup(grpcAX.Stop)

	routerLis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen router: %v", err)
	}
	grpcRouter := grpc.NewServer()
	ateenvv1alpha.RegisterProcessServiceServer(grpcRouter, procSrv)
	go func() { _ = grpcRouter.Serve(routerLis) }()
	t.Cleanup(grpcRouter.Stop)

	axClient, err := axexec.NewClient(axexec.Config{
		AXServerAddr: axLis.Addr().String(),
		RouterAddr:   routerLis.Addr().String(),
		Insecure:     true,
	})
	if err != nil {
		t.Fatalf("axexec.NewClient: %v", err)
	}
	axClient.SetTiming(5*time.Millisecond, 20*time.Millisecond, 5*time.Millisecond, 20*time.Millisecond, 5*time.Millisecond)
	t.Cleanup(func() { _ = axClient.Close() })

	spawner, err := NewAXSessionSpawner(AXSessionSpawnerConfig{
		Atespace:               "default",
		AgentImage:             "gcr.io/demo/ax-kube-agent:test",
		AgentGatewayName:       "kube-agents-agent-gw",
		PlatformAgentName:      "platform-agent",
		PodNamespace:           "kubeagents-system",
		InferenceCredentialURI: "ate-secret://k8s.io/default/kubeagents-system/platform-agent-inference-key-agent/api-key",
		SessionTTL:             0,
		TaskDeadline:           30 * time.Second,
		Bus:                    bus,
		RuntimeStateKV:         kv,
		Client:                 axClient,
	})
	if err != nil {
		t.Fatalf("NewAXSessionSpawner: %v", err)
	}
	t.Cleanup(func() { _ = spawner.Close() })

	return spawner, axSrv, procSrv, bus, kv
}

func publishSessionPrompt(t *testing.T, bus *lib.Client, addressee, taskID, contextID, text string) uint64 {
	t.Helper()
	payload, err := json.Marshal(lib.Message{
		MessageID: "msg-" + taskID,
		Role:      "user",
		Parts:     []lib.Part{{Kind: "text", Text: text}},
	})
	if err != nil {
		t.Fatalf("marshal message: %v", err)
	}
	env, err := lib.NewMessageEnvelope(
		lib.Party{Session: "gateway", AgentType: "gateway"},
		taskID,
		contextID,
		"corr-"+taskID,
		payload,
	)
	if err != nil {
		t.Fatalf("NewMessageEnvelope: %v", err)
	}
	seq, err := bus.PublishSeq(context.Background(), lib.TaskInSubject(addressee, taskID), env)
	if err != nil {
		t.Fatalf("PublishSeq: %v", err)
	}
	return seq
}

func waitForTaskFinal(t *testing.T, bus *lib.Client, addressee, taskID string) *lib.Task {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		task, err := bus.TasksGet(context.Background(), addressee, taskID)
		if err == nil && task.Final {
			return task
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for final task event on %s/%s", addressee, taskID)
	return nil
}

func coreAgentSuccessOutput(eventJSON, answer string) []byte {
	var buf bytes.Buffer
	initLine, _ := json.Marshal(coreagentwire.Event{Type: coreagentwire.TypeInit, Session: "sess"})
	buf.Write(initLine)
	buf.WriteByte('\n')
	if eventJSON != "" {
		evLine, _ := json.Marshal(coreagentwire.Event{Type: coreagentwire.TypeEvent, Event: json.RawMessage(eventJSON)})
		buf.Write(evLine)
		buf.WriteByte('\n')
	}
	resLine, _ := json.Marshal(coreagentwire.Event{Type: coreagentwire.TypeResult, Text: answer})
	buf.Write(resLine)
	buf.WriteByte('\n')
	return buf.Bytes()
}

func readGrant(ctx context.Context, kv jetstream.KeyValue, actorUID string) (axgrants.Grant, bool, error) {
	key, err := axgrants.Key(actorUID)
	if err != nil {
		return axgrants.Grant{}, false, err
	}
	entry, err := kv.Get(ctx, key)
	if err != nil {
		if err == jetstream.ErrKeyNotFound {
			return axgrants.Grant{}, false, nil
		}
		return axgrants.Grant{}, false, err
	}
	var g axgrants.Grant
	if err := json.Unmarshal(entry.Value(), &g); err != nil {
		return axgrants.Grant{}, false, err
	}
	return g, true, nil
}

func TestAXSessionSpawnerLifecycleAndReuse(t *testing.T) {
	ctx := context.Background()

	var (
		grantMu         sync.Mutex
		sawGrantInTurn1 *axgrants.Grant
		turnCount       int
		kvRef           jetstream.KeyValue
		expectedActor   string
	)

	spawner, axSrv, procSrv, bus, kv := startAXSessionTestEnv(t, func(_ string, stdin []byte) ([]byte, []byte, int32) {
		grantMu.Lock()
		turnCount++
		turn := turnCount
		kvLocal := kvRef
		actorUID := expectedActor
		grantMu.Unlock()

		if turn == 1 && kvLocal != nil && actorUID != "" {
			if g, ok, err := readGrant(context.Background(), kvLocal, actorUID); err == nil && ok {
				cp := g
				grantMu.Lock()
				sawGrantInTurn1 = &cp
				grantMu.Unlock()
			}
		}

		var env coreagentwire.Envelope
		_ = json.Unmarshal(bytes.TrimSpace(stdin), &env)
		if turn == 1 {
			return coreAgentSuccessOutput(`{"role":"user","text":"turn-1-history"}`, "answer-1"), nil, 0
		}
		return coreAgentSuccessOutput(`{"role":"user","text":"turn-2-history"}`, "answer-2"), nil, 0
	})

	podName := "session-otter-a1b2"
	axTaskName := spawner.axTaskName(podName)
	if len(axTaskName) > 63 {
		t.Fatalf("AX task name %q exceeds 63 chars", axTaskName)
	}
	grantMu.Lock()
	kvRef = kv
	expectedActor = "actor-uid-" + axTaskName
	grantMu.Unlock()

	// Seed non-session tasks that must never be listed or deleted by AXSessionSpawner.
	axSrv.mu.Lock()
	axSrv.tasks["default/platform-agent"] = &axv1alpha1.Task{
		Metadata: &axv1alpha1.ObjectMeta{
			Atespace: "default",
			Name:     "platform-agent",
			Labels:   map[string]string{axexec.LabelManagedBy: "hermes-bridge", axexec.LabelTaskMode: axexec.TaskModeShared},
		},
		Status: &axv1alpha1.TaskStatus{State: axv1alpha1.TaskState_TASK_STATE_RUNNING},
	}
	axSrv.tasks["default/cluster-agent-001"] = &axv1alpha1.Task{
		Metadata: &axv1alpha1.ObjectMeta{
			Atespace: "default",
			Name:     "cluster-agent-001",
			Labels:   map[string]string{axexec.LabelManagedBy: axGatewayManagedByValue, axexec.LabelTaskMode: axexec.TaskModeSession},
		},
		Status: &axv1alpha1.TaskStatus{State: axv1alpha1.TaskState_TASK_STATE_RUNNING},
	}
	axSrv.mu.Unlock()

	// Turn 1: publish to TASKS and call Spawn.
	seq1 := publishSessionPrompt(t, bus, podName, "task-1", "ctx-1", "hello turn 1")
	rec := &SessionRecord{
		Key:        "slack:C123:111",
		ContextID:  "ctx-1",
		BusSession: podName,
		Addressee:  podName,
	}
	gotPod, err := spawner.Spawn(ctx, rec, "task-1", "primer context", seq1)
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if gotPod != podName {
		t.Fatalf("Spawn returned %q, want %q", gotPod, podName)
	}

	task1 := waitForTaskFinal(t, bus, podName, "task-1")
	if task1.State != lib.StateCompleted {
		t.Fatalf("task-1 state = %q, want %q", task1.State, lib.StateCompleted)
	}
	if len(task1.Artifacts) != 1 || len(task1.Artifacts[0].Parts) != 2 || task1.Artifacts[0].Parts[0].Text != "answer-1" || task1.Artifacts[0].Parts[1].Kind != "data" {
		t.Fatalf("task-1 artifacts = %+v, want text answer-1 + chat data part", task1.Artifacts)
	}

	// Verify axgrants.Grant was active during turn 1 and revoked after turn 1.
	grantMu.Lock()
	g1 := sawGrantInTurn1
	grantMu.Unlock()
	if g1 == nil {
		t.Fatal("expected active axgrants.Grant during turn 1 execution")
	}
	if g1.Profile != axSessionProfileName || g1.SessionID != podName || g1.TaskName != axTaskName || g1.Atespace != "default" {
		t.Fatalf("unexpected grant during turn 1: %+v", g1)
	}
	if _, ok, err := readGrant(ctx, kv, expectedActor); err != nil || ok {
		t.Fatalf("expected grant revoked after turn 1, got ok=%v err=%v", ok, err)
	}

	// Wait briefly for ReleaseTurnAndMaybeSuspend to transition task to SUSPENDED.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		taskObj, gErr := axSrv.GetTask(ctx, &axv1alpha1.GetTaskRequest{Atespace: "default", Name: axTaskName})
		if gErr == nil && taskObj.GetStatus().GetState() == axv1alpha1.TaskState_TASK_STATE_SUSPENDED {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	taskObj, err := axSrv.GetTask(ctx, &axv1alpha1.GetTaskRequest{Atespace: "default", Name: axTaskName})
	if err != nil {
		t.Fatalf("GetTask after turn 1: %v", err)
	}
	if taskObj.GetStatus().GetState() != axv1alpha1.TaskState_TASK_STATE_SUSPENDED {
		t.Fatalf("task state after idle = %v, want TASK_STATE_SUSPENDED", taskObj.GetStatus().GetState())
	}
	if taskObj.GetMetadata().GetLabels()[axexec.LabelManagedBy] != axGatewayManagedByValue ||
		taskObj.GetMetadata().GetLabels()[axexec.LabelTaskMode] != axexec.TaskModeSession ||
		taskObj.GetMetadata().GetLabels()[axexec.LabelSessionHash] != axexec.SessionHash(podName) {
		t.Fatalf("unexpected AX task labels: %v", taskObj.GetMetadata().GetLabels())
	}

	// Verify Reusable, SessionPods, PodStarted, SessionPodUID while suspended.
	reusable, err := spawner.Reusable(ctx, podName)
	if err != nil || !reusable {
		t.Fatalf("Reusable(%q) = (%v, %v), want (true, nil)", podName, reusable, err)
	}
	pods, err := spawner.SessionPods(ctx)
	if err != nil {
		t.Fatalf("SessionPods: %v", err)
	}
	if len(pods) != 1 || pods[0].PodName != podName || pods[0].SessionKey != rec.Key || !pods[0].Reuse {
		t.Fatalf("SessionPods = %+v, want 1 session pod for %q", pods, podName)
	}
	started, err := spawner.PodStarted(ctx, podName)
	if err != nil || started.IsZero() {
		t.Fatalf("PodStarted = (%v, %v), want non-zero time", started, err)
	}
	uid, err := spawner.SessionPodUID(ctx, podName)
	if err != nil || uid != expectedActor {
		t.Fatalf("SessionPodUID = (%q, %v), want (%q, nil)", uid, err, expectedActor)
	}

	// Verify gzip history was written to runtime-state KV.
	histEntry, err := kv.Get(ctx, axHistoryKVPrefix+podName)
	if err != nil {
		t.Fatalf("expected gzip history in KV: %v", err)
	}
	if len(histEntry.Value()) < 2 || histEntry.Value()[0] != 0x1f || histEntry.Value()[1] != 0x8b {
		t.Fatalf("expected gzip magic header in KV history")
	}

	// Turn 2: follow-up turn reuses the same AX Task and carries history from KV.
	publishSessionPrompt(t, bus, podName, "task-2", "ctx-1", "follow-up turn 2")
	task2 := waitForTaskFinal(t, bus, podName, "task-2")
	if task2.State != lib.StateCompleted {
		t.Fatalf("task-2 state = %q, want %q", task2.State, lib.StateCompleted)
	}
	if len(task2.Artifacts) != 1 || task2.Artifacts[0].Parts[0].Text != "answer-2" {
		t.Fatalf("task-2 artifacts = %+v, want answer-2", task2.Artifacts)
	}

	procSrv.mu.Lock()
	if len(procSrv.seenEnvs) != 2 {
		t.Fatalf("seenEnvs len = %d, want 2", len(procSrv.seenEnvs))
	}
	if !strings.Contains(procSrv.seenEnvs[0].Message, "primer context") {
		t.Fatalf("turn 1 prompt missing primer: %q", procSrv.seenEnvs[0].Message)
	}
	if len(procSrv.seenEnvs[1].History) != 1 {
		t.Fatalf("turn 2 history len = %d, want 1", len(procSrv.seenEnvs[1].History))
	}
	procSrv.mu.Unlock()

	axSrv.mu.Lock()
	createCount := len(axSrv.createCalls)
	axSrv.mu.Unlock()
	if createCount != 1 {
		t.Fatalf("CreateTask called %d times, want 1 (reuse same AX Task)", createCount)
	}

	// Delete stops runner, revokes any grant, deletes only session task.
	if err := axgrants.Put(ctx, kv, axgrants.Grant{
		ActorUID:  expectedActor,
		TaskName:  axTaskName,
		SessionID: podName,
		Atespace:  "default",
		Profile:   axSessionProfileName,
		ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatalf("seed grant: %v", err)
	}
	if err := spawner.Delete(ctx, podName); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, ok, err := readGrant(ctx, kv, expectedActor); err != nil || ok {
		t.Fatalf("expected grant revoked on Delete, got ok=%v err=%v", ok, err)
	}
	reusable, err = spawner.Reusable(ctx, podName)
	if err != nil || reusable {
		t.Fatalf("Reusable after Delete = (%v, %v), want (false, nil)", reusable, err)
	}
	pods, err = spawner.SessionPods(ctx)
	if err != nil || len(pods) != 0 {
		t.Fatalf("SessionPods after Delete = (%+v, %v), want empty", pods, err)
	}

	// Verify platform-agent and cluster-agent-001 are untouched.
	axSrv.mu.Lock()
	_, hasPlatform := axSrv.tasks["default/platform-agent"]
	_, hasCluster := axSrv.tasks["default/cluster-agent-001"]
	_, hasSession := axSrv.tasks["default/"+axTaskName]
	axSrv.mu.Unlock()
	if !hasPlatform || !hasCluster || hasSession {
		t.Fatalf("tasks after Delete: platform=%v cluster=%v session=%v, want true/true/false", hasPlatform, hasCluster, hasSession)
	}
}

func TestAXSessionSpawnerWarmAndOrphans(t *testing.T) {
	ctx := context.Background()
	spawner, axSrv, _, _, _ := startAXSessionTestEnv(t, nil)

	if err := spawner.SpawnWarm(ctx, "session-warm-1234"); err != nil {
		t.Fatalf("SpawnWarm: %v", err)
	}
	warm, err := spawner.WarmPods(ctx)
	if err != nil {
		t.Fatalf("WarmPods: %v", err)
	}
	if len(warm) != 0 {
		t.Fatalf("WarmPods = %+v, want empty", warm)
	}

	crashedName := spawner.axTaskName("session-lynx-9999")
	axSrv.mu.Lock()
	axSrv.tasks["default/"+crashedName] = &axv1alpha1.Task{
		Metadata: &axv1alpha1.ObjectMeta{
			Atespace: "default",
			Name:     crashedName,
			Labels: map[string]string{
				axexec.LabelManagedBy: axGatewayManagedByValue,
				axexec.LabelTaskMode:  axexec.TaskModeSession,
				axLabelSessionPod:     "session-lynx-9999",
				axLabelSessionKey:     "slack:C9:1",
			},
		},
		Status: &axv1alpha1.TaskStatus{State: axv1alpha1.TaskState_TASK_STATE_CRASHED},
	}
	axSrv.tasks["default/platform-agent"] = &axv1alpha1.Task{
		Metadata: &axv1alpha1.ObjectMeta{
			Atespace: "default",
			Name:     "platform-agent",
			Labels:   map[string]string{axexec.LabelManagedBy: "hermes-bridge", axexec.LabelTaskMode: axexec.TaskModeShared},
		},
		Status: &axv1alpha1.TaskStatus{State: axv1alpha1.TaskState_TASK_STATE_CRASHED},
	}
	axSrv.mu.Unlock()

	orphans, err := spawner.TerminalOrphans(ctx)
	if err != nil {
		t.Fatalf("TerminalOrphans: %v", err)
	}
	if len(orphans) != 1 || orphans[0].PodName != "session-lynx-9999" || orphans[0].SessionKey != "slack:C9:1" {
		t.Fatalf("TerminalOrphans = %+v, want 1 crashed session orphan", orphans)
	}
}

func TestAXSessionSpawnerChatAnswerAndModelIdentity(t *testing.T) {
	ctx := context.Background()

	modelInfoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/model/info" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"model_name":"model-default","litellm_params":{"model":"vertex_ai/gemini-3.1-pro-preview"},"model_info":{"litellm_provider":"vertex_ai"}}]}`))
	}))
	defer modelInfoSrv.Close()

	replies := []string{
		"A PodDisruptionBudget limits voluntary disruptions such as drains and evictions. It does not protect against involuntary disruptions like node failures.",
		"Three ways to roll out the change:\n\n- **All at once**: fastest, highest blast radius.\n- **Region by region**: balanced speed and blast radius.\n- **Canary cluster first**: slowest, lowest blast radius.\n\nWhich one should I go with?",
		"payments-api is OOMKilled against its 64Mi memory limit.\n\n[next: raise payments-api's memory limit]",
	}
	var turnMu sync.Mutex
	var turnIdx int
	spawner, _, procSrv, bus, _ := startAXSessionTestEnv(t, func(_ string, _ []byte) ([]byte, []byte, int32) {
		turnMu.Lock()
		reply := replies[turnIdx]
		turnIdx++
		turnMu.Unlock()
		return coreAgentSuccessOutput(`{"role":"user","text":"turn"}`, reply), nil, 0
	})
	spawner.cfg.GeminiBaseURL = modelInfoSrv.URL

	podName := "session-chat-layout"
	rec := &SessionRecord{
		Key:        "slack:C1:layout",
		ContextID:  "ctx-layout",
		BusSession: podName,
		Addressee:  podName,
	}

	// Turn 1: headline + model identity injected into prompt.
	seq1 := publishSessionPrompt(t, bus, podName, "task-headline", "ctx-layout", "what is a PDB?")
	if _, err := spawner.Spawn(ctx, rec, "task-headline", "", seq1); err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	t1 := waitForTaskFinal(t, bus, podName, "task-headline")
	if t1.State != lib.StateCompleted || len(t1.Artifacts) != 1 || len(t1.Artifacts[0].Parts) != 2 {
		t.Fatalf("task-headline = %+v, want completed with text + chat data part", t1)
	}
	var msg1 chatmsg.Message
	if err := json.Unmarshal(t1.Artifacts[0].Parts[1].Data, &msg1); err != nil {
		t.Fatalf("unmarshal task-headline chat data: %v", err)
	}
	if msg1.Schema != chatmsg.Schema || msg1.Headline == "" {
		t.Fatalf("task-headline chat msg = %+v, want schema %q and non-empty headline", msg1, chatmsg.Schema)
	}

	// Turn 2: choices offered as buttons.
	publishSessionPrompt(t, bus, podName, "task-choices", "ctx-layout", "rollout options?")
	t2 := waitForTaskFinal(t, bus, podName, "task-choices")
	if t2.State != lib.StateCompleted || len(t2.Artifacts) != 1 || len(t2.Artifacts[0].Parts) != 2 {
		t.Fatalf("task-choices = %+v, want completed with text + chat data part", t2)
	}
	var msg2 chatmsg.Message
	if err := json.Unmarshal(t2.Artifacts[0].Parts[1].Data, &msg2); err != nil {
		t.Fatalf("unmarshal task-choices chat data: %v", err)
	}
	if len(msg2.Choices) < 2 {
		t.Fatalf("task-choices choices = %+v, want >= 2 choices", msg2.Choices)
	}

	// Turn 3: next-step button extracted and [next: ...] stripped from visible text.
	publishSessionPrompt(t, bus, podName, "task-next", "ctx-layout", "why OOMKilled?")
	t3 := waitForTaskFinal(t, bus, podName, "task-next")
	if t3.State != lib.StateCompleted || len(t3.Artifacts) != 1 || len(t3.Artifacts[0].Parts) != 2 {
		t.Fatalf("task-next = %+v, want completed with text + chat data part", t3)
	}
	if strings.Contains(t3.Artifacts[0].Parts[0].Text, "[next:") {
		t.Fatalf("task-next visible text leaked step line: %q", t3.Artifacts[0].Parts[0].Text)
	}
	var msg3 chatmsg.Message
	if err := json.Unmarshal(t3.Artifacts[0].Parts[1].Data, &msg3); err != nil {
		t.Fatalf("unmarshal task-next chat data: %v", err)
	}
	if len(msg3.Choices) != 1 || !msg3.Choices[0].Next || msg3.Choices[0].Text != "raise payments-api's memory limit" {
		t.Fatalf("task-next choices = %+v, want 1 next-step choice", msg3.Choices)
	}

	// Verify result artifact chunks carry LastChunk=true so chatmsg.ReadArtifact accepts the chat message.
	js, err := jetstream.New(bus.Conn())
	if err != nil {
		t.Fatalf("jetstream.New: %v", err)
	}
	stream, err := js.Stream(ctx, "TASKS")
	if err != nil {
		t.Fatalf("js.Stream: %v", err)
	}
	for _, taskID := range []string{"task-headline", "task-choices", "task-next"} {
		cons, err := stream.CreateOrUpdateConsumer(ctx, jetstream.ConsumerConfig{
			FilterSubject: lib.TaskEventsSubject(podName, taskID),
			DeliverPolicy: jetstream.DeliverAllPolicy,
			AckPolicy:     jetstream.AckNonePolicy,
		})
		if err != nil {
			t.Fatalf("consumer %s: %v", taskID, err)
		}
		msgs, err := cons.Fetch(10, jetstream.FetchMaxWait(time.Second))
		if err != nil {
			t.Fatalf("fetch %s: %v", taskID, err)
		}
		var chunks []lib.ArtifactUpdate
		for m := range msgs.Messages() {
			var env lib.Envelope
			if err := json.Unmarshal(m.Data(), &env); err == nil && env.Kind == lib.KindArtifactUpdate {
				var upd lib.ArtifactUpdate
				if err := json.Unmarshal(env.Payload, &upd); err == nil && upd.Artifact.Name == lib.ArtifactResult {
					chunks = append(chunks, upd)
				}
			}
		}
		if len(chunks) != 1 || !chunks[0].LastChunk {
			t.Fatalf("%s result chunks = %+v, want 1 chunk with LastChunk=true", taskID, chunks)
		}
		reading := chatmsg.ReadArtifact(chatmsg.Result, chunks)
		if reading.Message == nil || len(reading.Problems) > 0 {
			t.Fatalf("%s chatmsg.ReadArtifact = %+v, want valid chat message with no problems", taskID, reading)
		}
	}

	// Verify [RUNTIME MODEL IDENTITY] was injected into the core-agent prompt.
	procSrv.mu.Lock()
	firstPrompt := procSrv.seenEnvs[0].Message
	procSrv.mu.Unlock()
	if !strings.Contains(firstPrompt, "[RUNTIME MODEL IDENTITY]") || !strings.Contains(firstPrompt, "gemini-3.1-pro-preview") {
		t.Fatalf("turn 1 prompt missing [RUNTIME MODEL IDENTITY]: %q", firstPrompt)
	}
}
