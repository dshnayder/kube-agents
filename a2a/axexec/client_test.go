package axexec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	ateenvv1alpha "github.com/agent-substrate/env/proto/ateenv/v1alpha"
	axv1alpha1 "github.com/google/ax/pkg/apis/v1alpha1"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	ateapipb "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/gke-labs/kube-agents/a2a/axgrants"
)

type fakeAXServer struct {
	axv1alpha1.UnimplementedAXServer

	mu             sync.Mutex
	tasks          map[string]*axv1alpha1.Task
	gateways       map[string]*axv1alpha1.Gateway
	resumeFailures int
	resumeCalls    map[string]int
	deleteCalls    map[string]int
	listPageCap    int
	gatewayCreates int
	gatewayUpdates int
}

func newFakeAXServer() *fakeAXServer {
	return &fakeAXServer{
		tasks:       make(map[string]*axv1alpha1.Task),
		gateways:    make(map[string]*axv1alpha1.Gateway),
		resumeCalls: make(map[string]int),
		deleteCalls: make(map[string]int),
	}
}

func (s *fakeAXServer) GetGateway(_ context.Context, req *axv1alpha1.GetGatewayRequest) (*axv1alpha1.Gateway, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := req.GetAtespace() + "/" + req.GetName()
	gw, ok := s.gateways[key]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "gateway %s not found", key)
	}
	return proto.Clone(gw).(*axv1alpha1.Gateway), nil
}

func (s *fakeAXServer) CreateGateway(_ context.Context, req *axv1alpha1.CreateGatewayRequest) (*axv1alpha1.Gateway, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	in := req.GetGateway()
	key := in.GetMetadata().GetAtespace() + "/" + in.GetMetadata().GetName()
	if _, exists := s.gateways[key]; exists {
		return nil, status.Errorf(codes.AlreadyExists, "gateway %s already exists", key)
	}
	s.gateways[key] = proto.Clone(in).(*axv1alpha1.Gateway)
	s.gatewayCreates++
	return proto.Clone(in).(*axv1alpha1.Gateway), nil
}

func (s *fakeAXServer) UpdateGateway(_ context.Context, req *axv1alpha1.UpdateGatewayRequest) (*axv1alpha1.Gateway, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	in := req.GetGateway()
	key := in.GetMetadata().GetAtespace() + "/" + in.GetMetadata().GetName()
	if _, exists := s.gateways[key]; !exists {
		return nil, status.Errorf(codes.NotFound, "gateway %s not found", key)
	}
	s.gateways[key] = proto.Clone(in).(*axv1alpha1.Gateway)
	s.gatewayUpdates++
	return proto.Clone(in).(*axv1alpha1.Gateway), nil
}

func (s *fakeAXServer) GetTask(_ context.Context, req *axv1alpha1.GetTaskRequest) (*axv1alpha1.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := req.GetAtespace() + "/" + req.GetName()
	t, ok := s.tasks[key]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "task %s not found", key)
	}
	return proto.Clone(t).(*axv1alpha1.Task), nil
}

func (s *fakeAXServer) CreateTask(_ context.Context, req *axv1alpha1.CreateTaskRequest) (*axv1alpha1.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	in := req.GetTask()
	key := in.GetMetadata().GetAtespace() + "/" + in.GetMetadata().GetName()
	if _, exists := s.tasks[key]; exists {
		return nil, status.Errorf(codes.AlreadyExists, "task %s already exists", key)
	}
	stored := proto.Clone(in).(*axv1alpha1.Task)
	if stored.Status == nil {
		stored.Status = &axv1alpha1.TaskStatus{}
	}
	stored.Status.State = axv1alpha1.TaskState_TASK_STATE_SUSPENDED
	stored.Status.Actor = stored.GetMetadata().GetName()
	stored.Status.ActorUid = "uid-" + stored.GetMetadata().GetName()
	s.tasks[key] = stored
	return proto.Clone(stored).(*axv1alpha1.Task), nil
}

func (s *fakeAXServer) ResumeTask(_ context.Context, req *axv1alpha1.ResumeTaskRequest) (*axv1alpha1.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := req.GetAtespace() + "/" + req.GetName()
	s.resumeCalls[key]++
	if s.resumeFailures > 0 {
		s.resumeFailures--
		return nil, status.Errorf(codes.ResourceExhausted, "no worker has room")
	}
	t, ok := s.tasks[key]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "task %s not found", key)
	}
	t.Status.State = axv1alpha1.TaskState_TASK_STATE_RUNNING
	t.Status.Conditions = []*axv1alpha1.Condition{
		{Type: axv1alpha1.ConditionWorkspaceReady, Status: "True"},
		{Type: axv1alpha1.ConditionReady, Status: "True"},
	}
	return proto.Clone(t).(*axv1alpha1.Task), nil
}

func (s *fakeAXServer) SuspendTask(_ context.Context, req *axv1alpha1.SuspendTaskRequest) (*axv1alpha1.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := req.GetAtespace() + "/" + req.GetName()
	t, ok := s.tasks[key]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "task %s not found", key)
	}
	t.Status.State = axv1alpha1.TaskState_TASK_STATE_SUSPENDED
	t.Status.Conditions = nil
	return proto.Clone(t).(*axv1alpha1.Task), nil
}

func (s *fakeAXServer) DeleteTask(_ context.Context, req *axv1alpha1.DeleteTaskRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := req.GetAtespace() + "/" + req.GetName()
	if _, ok := s.tasks[key]; !ok {
		return nil, status.Errorf(codes.NotFound, "task %s not found", key)
	}
	delete(s.tasks, key)
	s.deleteCalls[key]++
	return &emptypb.Empty{}, nil
}

func (s *fakeAXServer) ListTasks(_ context.Context, req *axv1alpha1.ListTasksRequest) (*axv1alpha1.ListTasksResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var keys []string
	prefix := req.GetAtespace() + "/"
	for key := range s.tasks {
		if strings.HasPrefix(key, prefix) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	start := 0
	if tok := req.GetPageToken(); tok != "" {
		start = len(keys)
		for i, k := range keys {
			if k > tok {
				start = i
				break
			}
		}
	}
	limit := int(req.GetPageSize())
	if s.listPageCap > 0 && (limit <= 0 || limit > s.listPageCap) {
		limit = s.listPageCap
	}
	if limit <= 0 {
		limit = 50
	}
	end := min(start+limit, len(keys))
	tasks := make([]*axv1alpha1.Task, 0, end-start)
	for _, k := range keys[start:end] {
		tasks = append(tasks, proto.Clone(s.tasks[k]).(*axv1alpha1.Task))
	}
	next := ""
	if end < len(keys) {
		next = keys[end-1]
	}
	return &axv1alpha1.ListTasksResponse{Tasks: tasks, NextPageToken: next}, nil
}

type fakeProcessServer struct {
	ateenvv1alpha.UnimplementedProcessServiceServer

	mu             sync.Mutex
	nextID         int
	targetHeaders  []string
	stdinByProc    map[string][]byte
	stdinClosed    map[string]chan struct{}
	streamRequests []*ateenvv1alpha.StreamProcessOutputRequest
	streamHook     func(attempt int, req *ateenvv1alpha.StreamProcessOutputRequest, stream grpc.ServerStreamingServer[ateenvv1alpha.ProcessOutput]) (bool, error)
	getProcessHook func(req *ateenvv1alpha.GetProcessRequest) (*ateenvv1alpha.Process, error)
	onStreamStart  func()
	stdout         []byte
	stderr         []byte
	exitCode       int32
}

func newFakeProcessServer() *fakeProcessServer {
	return &fakeProcessServer{
		stdinByProc: make(map[string][]byte),
		stdinClosed: make(map[string]chan struct{}),
	}
}

func (p *fakeProcessServer) StartProcess(ctx context.Context, req *ateenvv1alpha.StartProcessRequest) (*ateenvv1alpha.Process, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.nextID++
	id := fmt.Sprintf("proc-%d", p.nextID)
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if vals := md.Get(TargetActorHeader); len(vals) > 0 {
			p.targetHeaders = append(p.targetHeaders, vals[0])
		}
	}
	if req.GetStdin() {
		p.stdinClosed[id] = make(chan struct{})
	}
	return &ateenvv1alpha.Process{
		ProcessId: id,
		Command:   slices.Clone(req.GetCommand()),
		State:     ateenvv1alpha.ProcessState_PROCESS_STATE_RUNNING,
	}, nil
}

func (p *fakeProcessServer) WriteProcessInput(stream grpc.ClientStreamingServer[ateenvv1alpha.WriteProcessInputRequest, ateenvv1alpha.WriteProcessInputResponse]) error {
	var procID string
	var buf bytes.Buffer
	var sawClose bool
	for {
		req, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if procID == "" {
			procID = req.GetProcessId()
		}
		_, _ = buf.Write(req.GetData())
		if req.GetClose() {
			sawClose = true
		}
	}
	p.mu.Lock()
	p.stdinByProc[procID] = append(p.stdinByProc[procID], buf.Bytes()...)
	ch := p.stdinClosed[procID]
	if sawClose && ch != nil {
		delete(p.stdinClosed, procID)
		close(ch)
	}
	p.mu.Unlock()
	return stream.SendAndClose(&ateenvv1alpha.WriteProcessInputResponse{})
}

func (p *fakeProcessServer) StreamProcessOutput(req *ateenvv1alpha.StreamProcessOutputRequest, stream grpc.ServerStreamingServer[ateenvv1alpha.ProcessOutput]) error {
	p.mu.Lock()
	p.streamRequests = append(p.streamRequests, proto.Clone(req).(*ateenvv1alpha.StreamProcessOutputRequest))
	attempt := len(p.streamRequests)
	stdinCh := p.stdinClosed[req.GetProcessId()]
	hook := p.streamHook
	onStart := p.onStreamStart
	stdout := p.stdout
	stderr := p.stderr
	exitCode := p.exitCode
	p.mu.Unlock()

	if stdinCh != nil {
		select {
		case <-stdinCh:
		case <-stream.Context().Done():
			return stream.Context().Err()
		}
	}
	if onStart != nil {
		onStart()
	}
	if hook != nil {
		if handled, err := hook(attempt, req, stream); handled {
			return err
		}
	}
	if int(req.GetStdoutOffset()) < len(stdout) {
		if err := stream.Send(&ateenvv1alpha.ProcessOutput{
			Output: &ateenvv1alpha.ProcessOutput_Stdout{Stdout: stdout[req.GetStdoutOffset():]},
		}); err != nil {
			return err
		}
	}
	if int(req.GetStderrOffset()) < len(stderr) {
		if err := stream.Send(&ateenvv1alpha.ProcessOutput{
			Output: &ateenvv1alpha.ProcessOutput_Stderr{Stderr: stderr[req.GetStderrOffset():]},
		}); err != nil {
			return err
		}
	}
	return stream.Send(&ateenvv1alpha.ProcessOutput{
		Output: &ateenvv1alpha.ProcessOutput_Exit{
			Exit: &ateenvv1alpha.Process{
				ProcessId: req.GetProcessId(),
				State:     ateenvv1alpha.ProcessState_PROCESS_STATE_EXITED,
				ExitCode:  exitCode,
			},
		},
	})
}

func (p *fakeProcessServer) GetProcess(_ context.Context, req *ateenvv1alpha.GetProcessRequest) (*ateenvv1alpha.Process, error) {
	p.mu.Lock()
	hook := p.getProcessHook
	p.mu.Unlock()
	if hook != nil {
		return hook(req)
	}
	return &ateenvv1alpha.Process{
		ProcessId: req.GetProcessId(),
		State:     ateenvv1alpha.ProcessState_PROCESS_STATE_RUNNING,
	}, nil
}

func startTestClient(t *testing.T) (*Client, *fakeAXServer, *fakeProcessServer) {
	t.Helper()

	axLis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ax: %v", err)
	}
	axSrv := grpc.NewServer()
	fakeAX := newFakeAXServer()
	axv1alpha1.RegisterAXServer(axSrv, fakeAX)
	go func() { _ = axSrv.Serve(axLis) }()
	t.Cleanup(axSrv.Stop)

	routerLis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen router: %v", err)
	}
	routerSrv := grpc.NewServer()
	fakeProc := newFakeProcessServer()
	ateenvv1alpha.RegisterProcessServiceServer(routerSrv, fakeProc)
	go func() { _ = routerSrv.Serve(routerLis) }()
	t.Cleanup(routerSrv.Stop)

	cl, err := NewClient(Config{
		AXServerAddr:           axLis.Addr().String(),
		RouterAddr:             routerLis.Addr().String(),
		Insecure:               true,
		ResumeInitialBackoff:   5 * time.Millisecond,
		ResumeMaxBackoff:       20 * time.Millisecond,
		ReadyPollInterval:      5 * time.Millisecond,
		ReResumeInterval:       20 * time.Millisecond,
		GetProcessPollInterval: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = cl.Close() })
	return cl, fakeAX, fakeProc
}

func startTestKV(t *testing.T) jetstream.KeyValue {
	t.Helper()
	srv, err := server.NewServer(&server.Options{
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
	go srv.Start()
	t.Cleanup(srv.Shutdown)
	if !srv.ReadyForConnections(10 * time.Second) {
		t.Fatal("nats server not ready")
	}
	nc, err := nats.Connect(srv.ClientURL())
	if err != nil {
		t.Fatalf("connect nats: %v", err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatalf("new jetstream: %v", err)
	}
	kv, err := js.CreateKeyValue(context.Background(), jetstream.KeyValueConfig{
		Bucket: axgrants.DefaultKVBucket,
	})
	if err != nil {
		t.Fatalf("create kv: %v", err)
	}
	return kv
}

func TestEnsureAndResumeTaskRetryBackoff(t *testing.T) {
	cl, fakeAX, _ := startTestClient(t)
	fakeAX.resumeFailures = 2

	actor, actorUID, err := cl.EnsureAndResumeTask(
		context.Background(),
		"default",
		"worker-1",
		nil,
		func(ctx context.Context, atespace, taskName string) (*axv1alpha1.Task, error) {
			return cl.CreateOrGetTask(ctx, atespace, taskName, nil, &axv1alpha1.TaskSpec{})
		},
	)
	if err != nil {
		t.Fatalf("EnsureAndResumeTask: %v", err)
	}
	if actor != "worker-1" || actorUID != "uid-worker-1" {
		t.Fatalf("got (%q, %q), want (worker-1, uid-worker-1)", actor, actorUID)
	}
	fakeAX.mu.Lock()
	calls := fakeAX.resumeCalls["default/worker-1"]
	fakeAX.mu.Unlock()
	if calls != 3 {
		t.Fatalf("resumeCalls = %d, want 3 (2 ResourceExhausted + 1 success)", calls)
	}
}

func TestRunProcessStreamReconnectAndGrantBracket(t *testing.T) {
	cl, _, fakeProc := startTestClient(t)
	kv := startTestKV(t)

	fakeProc.stdout = []byte("hello world from actor\n")
	fakeProc.stderr = []byte("warn line\n")
	fakeProc.exitCode = 0

	var grantPresentDuringRun bool
	fakeProc.onStreamStart = func() {
		key, err := axgrants.Key("uid-actor-1")
		if err == nil {
			if _, err := kv.Get(context.Background(), key); err == nil {
				grantPresentDuringRun = true
			}
		}
	}
	fakeProc.streamHook = func(attempt int, req *ateenvv1alpha.StreamProcessOutputRequest, stream grpc.ServerStreamingServer[ateenvv1alpha.ProcessOutput]) (bool, error) {
		if attempt == 1 {
			if err := stream.Send(&ateenvv1alpha.ProcessOutput{
				Output: &ateenvv1alpha.ProcessOutput_Stdout{Stdout: []byte("hello ")},
			}); err != nil {
				return true, err
			}
			return true, status.Error(codes.Internal, "http2 stream reset")
		}
		return false, nil
	}

	res, err := cl.RunProcess(
		context.Background(),
		"default",
		"actor-1",
		ProcessSpec{
			Command: []string{"/bin/echo", "hi"},
			Cwd:     "/workspace",
			Stdin:   []byte("input payload"),
		},
		&GrantOptions{
			KV: kv,
			Grant: axgrants.Grant{
				ActorUID:  "uid-actor-1",
				TaskName:  "task-1",
				SessionID: "sess-1",
				Atespace:  "default",
			},
		},
	)
	if err != nil {
		t.Fatalf("RunProcess: %v", err)
	}
	if string(res.Stdout) != "hello world from actor\n" {
		t.Fatalf("stdout = %q, want %q", string(res.Stdout), "hello world from actor\n")
	}
	if string(res.Stderr) != "warn line\n" {
		t.Fatalf("stderr = %q, want %q", string(res.Stderr), "warn line\n")
	}
	if res.ExitCode != 0 {
		t.Fatalf("exitCode = %d, want 0", res.ExitCode)
	}
	if !grantPresentDuringRun {
		t.Fatal("expected axgrants entry to exist in KV during process execution")
	}
	key, _ := axgrants.Key("uid-actor-1")
	if _, err := kv.Get(context.Background(), key); !errors.Is(err, jetstream.ErrKeyNotFound) {
		t.Fatalf("expected axgrants entry to be deleted after RunProcess, got err=%v", err)
	}

	fakeProc.mu.Lock()
	reqs := len(fakeProc.streamRequests)
	secondOffset := int64(-1)
	if reqs >= 2 {
		secondOffset = fakeProc.streamRequests[1].GetStdoutOffset()
	}
	fakeProc.mu.Unlock()
	if reqs != 2 || secondOffset != 6 {
		t.Fatalf("stream reconnect requests = %d, second StdoutOffset = %d, want 2 and 6", reqs, secondOffset)
	}
}

type staticBinder struct {
	mu  sync.Mutex
	kv  jetstream.KeyValue
	err error
}

func (b *staticBinder) KeyValue(_ context.Context, _ string) (jetstream.KeyValue, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.kv, b.err
}

func (b *staticBinder) set(kv jetstream.KeyValue, err error) {
	b.mu.Lock()
	b.kv = kv
	b.err = err
	b.mu.Unlock()
}

func TestRunProcessFailsClosedOnGrantError(t *testing.T) {
	cl, _, fakeProc := startTestClient(t)
	realKV := startTestKV(t)
	binder := &staticBinder{err: nats.ErrPermissionViolation}

	lazyKV, err := axgrants.BindLazyKV(
		context.Background(),
		binder,
		axgrants.DefaultKVBucket,
		axgrants.WithInitialAttempts(1),
	)
	if !errors.Is(err, nats.ErrPermissionViolation) {
		t.Fatalf("BindLazyKV err = %v, want ErrPermissionViolation", err)
	}

	// Put error must fail closed before StartProcess is called.
	_, err = cl.RunProcess(
		context.Background(),
		"default",
		"actor-1",
		ProcessSpec{Command: []string{"/bin/echo", "hi"}},
		&GrantOptions{
			KV:       lazyKV,
			Required: true,
			Grant: axgrants.Grant{
				ActorUID: "uid-actor-fail-closed",
				TaskName: "task-fail-closed",
			},
		},
	)
	if !errors.Is(err, nats.ErrPermissionViolation) {
		t.Fatalf("RunProcess err = %v, want ErrPermissionViolation", err)
	}

	// Required grant with nil KV or empty ActorUID must also fail closed.
	if _, err := cl.RunProcess(
		context.Background(),
		"default",
		"actor-1",
		ProcessSpec{Command: []string{"/bin/echo", "hi"}},
		&GrantOptions{Required: true, Grant: axgrants.Grant{ActorUID: "uid-1", TaskName: "task-nil-kv"}},
	); err == nil {
		t.Fatal("RunProcess with Required=true and nil KV must fail closed")
	}
	if _, err := cl.RunProcess(
		context.Background(),
		"default",
		"actor-1",
		ProcessSpec{Command: []string{"/bin/echo", "hi"}},
		&GrantOptions{KV: realKV, Required: true, Grant: axgrants.Grant{TaskName: "task-empty-uid"}},
	); err == nil {
		t.Fatal("RunProcess with Required=true and empty ActorUID must fail closed")
	}

	fakeProc.mu.Lock()
	startsBeforeRecovery := fakeProc.nextID
	fakeProc.mu.Unlock()
	if startsBeforeRecovery != 0 {
		t.Fatalf("StartProcess calls before recovery = %d, want 0", startsBeforeRecovery)
	}

	// Once NATS permissions recover, LazyKV binds on the next turn and runs cleanly.
	binder.set(realKV, nil)
	fakeProc.stdout = []byte("recovered\n")
	res, err := cl.RunProcess(
		context.Background(),
		"default",
		"actor-1",
		ProcessSpec{Command: []string{"/bin/echo", "hi"}},
		&GrantOptions{
			KV:       lazyKV,
			Required: true,
			Grant: axgrants.Grant{
				ActorUID: "uid-actor-fail-closed",
				TaskName: "task-fail-closed",
			},
		},
	)
	if err != nil {
		t.Fatalf("RunProcess after recovery: %v", err)
	}
	if string(res.Stdout) != "recovered\n" {
		t.Fatalf("stdout = %q, want %q", string(res.Stdout), "recovered\n")
	}
	fakeProc.mu.Lock()
	startsAfterRecovery := fakeProc.nextID
	fakeProc.mu.Unlock()
	if startsAfterRecovery != 1 {
		t.Fatalf("StartProcess calls after recovery = %d, want 1", startsAfterRecovery)
	}
}

func TestReapExpiredTasks(t *testing.T) {
	cl, fakeAX, _ := startTestClient(t)
	now := time.Date(2026, 12, 4, 18, 0, 0, 0, time.UTC)
	cl.SetNow(func() time.Time { return now })
	fakeAX.listPageCap = 2

	expiredName := SessionTaskName("platform-agent", "expired-sess")
	freshName := SessionTaskName("platform-agent", "fresh-sess")
	activeName := SessionTaskName("platform-agent", "active-sess")
	ephName, err := EphemeralTaskName("platform-agent")
	if err != nil {
		t.Fatalf("EphemeralTaskName: %v", err)
	}

	mkTask := func(name, mode, managedBy string, state axv1alpha1.TaskState, updated time.Time) *axv1alpha1.Task {
		return &axv1alpha1.Task{
			Metadata: &axv1alpha1.ObjectMeta{
				Atespace:   "default",
				Name:       name,
				UpdateTime: timestamppb.New(updated),
				Labels: map[string]string{
					LabelManagedBy: managedBy,
					LabelTaskMode:  mode,
					LabelBaseTask:  "platform-agent",
				},
			},
			Status: &axv1alpha1.TaskStatus{State: state},
		}
	}

	fakeAX.mu.Lock()
	fakeAX.tasks["default/"+expiredName] = mkTask(expiredName, TaskModeSession, "hermes-bridge", axv1alpha1.TaskState_TASK_STATE_SUSPENDED, now.Add(-2*time.Hour))
	fakeAX.tasks["default/"+freshName] = mkTask(freshName, TaskModeSession, "hermes-bridge", axv1alpha1.TaskState_TASK_STATE_SUSPENDED, now.Add(-10*time.Minute))
	fakeAX.tasks["default/"+activeName] = mkTask(activeName, TaskModeSession, "hermes-bridge", axv1alpha1.TaskState_TASK_STATE_SUSPENDED, now.Add(-2*time.Hour))
	fakeAX.tasks["default/"+ephName] = mkTask(ephName, TaskModeEphemeral, "hermes-bridge", axv1alpha1.TaskState_TASK_STATE_RUNNING, now.Add(-2*time.Hour))
	fakeAX.tasks["default/platform-agent"] = mkTask("platform-agent", TaskModeSession, "hermes-bridge", axv1alpha1.TaskState_TASK_STATE_SUSPENDED, now.Add(-48*time.Hour))
	fakeAX.tasks["default/unmanaged-s-111111111111"] = mkTask("unmanaged-s-111111111111", TaskModeSession, "other", axv1alpha1.TaskState_TASK_STATE_SUSPENDED, now.Add(-48*time.Hour))
	fakeAX.mu.Unlock()

	cl.AcquireTurn("default", activeName)

	reaped := cl.ReapExpiredTasks(context.Background(), ReapFilter{
		Atespace:    "default",
		ManagedBy:   "hermes-bridge",
		DefaultTask: "platform-agent",
		TTL:         time.Hour,
	})
	if reaped != 2 {
		t.Fatalf("ReapExpiredTasks = %d, want 2", reaped)
	}

	fakeAX.mu.Lock()
	defer fakeAX.mu.Unlock()
	if _, ok := fakeAX.tasks["default/"+expiredName]; ok {
		t.Errorf("expired session task %s was not deleted", expiredName)
	}
	if _, ok := fakeAX.tasks["default/"+ephName]; ok {
		t.Errorf("expired ephemeral task %s was not deleted", ephName)
	}
	for _, keep := range []string{freshName, activeName, "platform-agent", "unmanaged-s-111111111111"} {
		if _, ok := fakeAX.tasks["default/"+keep]; !ok {
			t.Errorf("task %s should not have been deleted", keep)
		}
	}
}

func TestEnsureGatewayCreateNoopAndUpdate(t *testing.T) {
	cl, fakeAX, _ := startTestClient(t)
	gw := &axv1alpha1.Gateway{
		Metadata: &axv1alpha1.ObjectMeta{Atespace: "default", Name: "agent-gw"},
		Spec: &axv1alpha1.GatewaySpec{
			Egress: []*ateapipb.EgressRule{{
				Http: &ateapipb.HttpRule{Hostnames: []string{"inference-gateway.ns.svc"}},
			}},
		},
	}

	if err := cl.EnsureGateway(context.Background(), gw); err != nil {
		t.Fatalf("first EnsureGateway: %v", err)
	}
	if err := cl.EnsureGateway(context.Background(), gw); err != nil {
		t.Fatalf("second EnsureGateway: %v", err)
	}
	gwUpdated := proto.Clone(gw).(*axv1alpha1.Gateway)
	gwUpdated.Spec.Egress[0].Http.Hostnames = append(gwUpdated.Spec.Egress[0].Http.Hostnames, "extra.ns.svc")
	if err := cl.EnsureGateway(context.Background(), gwUpdated); err != nil {
		t.Fatalf("third EnsureGateway: %v", err)
	}

	fakeAX.mu.Lock()
	creates, updates := fakeAX.gatewayCreates, fakeAX.gatewayUpdates
	fakeAX.mu.Unlock()
	if creates != 1 || updates != 1 {
		t.Fatalf("gateway creates=%d updates=%d, want 1 and 1", creates, updates)
	}
}
