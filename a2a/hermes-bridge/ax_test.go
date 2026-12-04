package hermesbridge

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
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
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/gke-labs/kube-agents/a2a/axexec"
	"github.com/gke-labs/kube-agents/a2a/axgrants"
	"github.com/gke-labs/kube-agents/a2a/capability"
	"github.com/gke-labs/kube-agents/a2a/lib"
	"github.com/gke-labs/kube-agents/a2a/lib/coreagentwire"
)

type fakeAXServer struct {
	axv1alpha1.UnimplementedAXServer

	mu              sync.Mutex
	tasks           map[string]*axv1alpha1.Task
	gateways        map[string]*axv1alpha1.Gateway
	resumeFailures  int
	resumeCalls     map[string]int
	suspendCalls    map[string]int
	deleteCalls     map[string]int
	listPageCap     int
	createdTasks    []*axv1alpha1.Task
	createdGateways []*axv1alpha1.Gateway
	updatedGateways []*axv1alpha1.Gateway
	suspendNotified chan string
	deleteNotified  chan string
}

func newFakeAXServer() *fakeAXServer {
	return &fakeAXServer{
		tasks:           make(map[string]*axv1alpha1.Task),
		gateways:        make(map[string]*axv1alpha1.Gateway),
		resumeCalls:     make(map[string]int),
		suspendCalls:    make(map[string]int),
		deleteCalls:     make(map[string]int),
		suspendNotified: make(chan string, 32),
		deleteNotified:  make(chan string, 32),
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
	stored := proto.Clone(in).(*axv1alpha1.Gateway)
	s.gateways[key] = stored
	s.createdGateways = append(s.createdGateways, proto.Clone(stored).(*axv1alpha1.Gateway))
	return proto.Clone(stored).(*axv1alpha1.Gateway), nil
}

func (s *fakeAXServer) UpdateGateway(_ context.Context, req *axv1alpha1.UpdateGatewayRequest) (*axv1alpha1.Gateway, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	in := req.GetGateway()
	key := in.GetMetadata().GetAtespace() + "/" + in.GetMetadata().GetName()
	if _, exists := s.gateways[key]; !exists {
		return nil, status.Errorf(codes.NotFound, "gateway %s not found", key)
	}
	stored := proto.Clone(in).(*axv1alpha1.Gateway)
	s.gateways[key] = stored
	s.updatedGateways = append(s.updatedGateways, proto.Clone(stored).(*axv1alpha1.Gateway))
	return proto.Clone(stored).(*axv1alpha1.Gateway), nil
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
	if tpl := in.GetSpec().GetProfile().GetAteTemplate().GetName(); tpl != "" {
		return nil, status.Errorf(codes.Unimplemented, "spec.profile.ateTemplate is not supported on stock ax-server")
	}
	key := in.GetMetadata().GetAtespace() + "/" + in.GetMetadata().GetName()
	if _, exists := s.tasks[key]; exists {
		return nil, status.Errorf(codes.AlreadyExists, "task %s already exists", key)
	}
	stored := proto.Clone(in).(*axv1alpha1.Task)
	if stored.Metadata != nil {
		now := timestamppb.Now()
		if stored.Metadata.CreateTime == nil {
			stored.Metadata.CreateTime = now
		}
		if stored.Metadata.UpdateTime == nil {
			stored.Metadata.UpdateTime = now
		}
	}
	if stored.Status == nil {
		stored.Status = &axv1alpha1.TaskStatus{}
	}
	stored.Status.State = axv1alpha1.TaskState_TASK_STATE_SUSPENDED
	stored.Status.Actor = stored.GetMetadata().GetName()
	if stored.Status.ActorUid == "" {
		stored.Status.ActorUid = "uid-" + stored.GetMetadata().GetName()
	}
	s.tasks[key] = stored
	s.createdTasks = append(s.createdTasks, proto.Clone(stored).(*axv1alpha1.Task))
	return proto.Clone(stored).(*axv1alpha1.Task), nil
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
		idx, err := strconv.Atoi(tok)
		if err != nil || idx < 0 || idx > len(keys) {
			return nil, status.Errorf(codes.InvalidArgument, "invalid page_token %q", tok)
		}
		start = idx
	}
	limit := int(req.GetPageSize())
	if limit <= 0 {
		limit = 50
	}
	if s.listPageCap > 0 && limit > s.listPageCap {
		limit = s.listPageCap
	}
	end := min(start+limit, len(keys))
	out := make([]*axv1alpha1.Task, 0, end-start)
	for _, k := range keys[start:end] {
		out = append(out, proto.Clone(s.tasks[k]).(*axv1alpha1.Task))
	}
	nextToken := ""
	if end < len(keys) {
		nextToken = strconv.Itoa(end)
	}
	return &axv1alpha1.ListTasksResponse{
		Tasks:         out,
		NextPageToken: nextToken,
	}, nil
}

func (s *fakeAXServer) DeleteTask(_ context.Context, req *axv1alpha1.DeleteTaskRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	key := req.GetAtespace() + "/" + req.GetName()
	if _, ok := s.tasks[key]; !ok {
		s.mu.Unlock()
		return nil, status.Errorf(codes.NotFound, "task %s not found", key)
	}
	delete(s.tasks, key)
	s.deleteCalls[key]++
	s.mu.Unlock()

	select {
	case s.deleteNotified <- key:
	default:
	}
	return &emptypb.Empty{}, nil
}

func (s *fakeAXServer) ResumeTask(_ context.Context, req *axv1alpha1.ResumeTaskRequest) (*axv1alpha1.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := req.GetAtespace() + "/" + req.GetName()
	s.resumeCalls[key]++
	if s.resumeFailures > 0 {
		s.resumeFailures--
		return nil, status.Errorf(codes.ResourceExhausted, "actor capacity temporarily full")
	}
	t, ok := s.tasks[key]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "task %s not found", key)
	}
	t.Status.State = axv1alpha1.TaskState_TASK_STATE_RUNNING
	if t.Status.Actor == "" {
		t.Status.Actor = req.GetName()
	}
	if t.Status.ActorUid == "" {
		t.Status.ActorUid = "uid-" + req.GetName()
	}
	t.Status.Conditions = []*axv1alpha1.Condition{
		{Type: axv1alpha1.ConditionWorkspaceReady, Status: "True"},
		{Type: axv1alpha1.ConditionReady, Status: "True"},
	}
	return proto.Clone(t).(*axv1alpha1.Task), nil
}

func (s *fakeAXServer) SuspendTask(_ context.Context, req *axv1alpha1.SuspendTaskRequest) (*axv1alpha1.Task, error) {
	s.mu.Lock()
	key := req.GetAtespace() + "/" + req.GetName()
	t, ok := s.tasks[key]
	if !ok {
		s.mu.Unlock()
		return nil, status.Errorf(codes.NotFound, "task %s not found", key)
	}
	s.suspendCalls[key]++
	t.Status.State = axv1alpha1.TaskState_TASK_STATE_SUSPENDED
	t.Status.Conditions = nil
	cloned := proto.Clone(t).(*axv1alpha1.Task)
	s.mu.Unlock()

	select {
	case s.suspendNotified <- key:
	default:
	}
	return cloned, nil
}

type recordedProcessCall struct {
	processID   string
	targetActor string
	clientCN    string
	command     []string
	cwd         string
	env         map[string]string
	stdinOpen   bool
	stdinBytes  []byte
}

type fakeProcessServer struct {
	ateenvv1alpha.UnimplementedProcessServiceServer

	mu              sync.Mutex
	nextID          int
	calls           []recordedProcessCall
	stdinByProc     map[string][]byte
	stdinClosed     map[string]chan struct{}
	streamRequests  []*ateenvv1alpha.StreamProcessOutputRequest
	dropFirstStream bool
	streamHook      func(attempt int, req *ateenvv1alpha.StreamProcessOutputRequest, stream grpc.ServerStreamingServer[ateenvv1alpha.ProcessOutput]) (bool, error)
	getProcessHook  func(req *ateenvv1alpha.GetProcessRequest) (*ateenvv1alpha.Process, error)
	getProcessCalls int
	signals         []ateenvv1alpha.Signal
	holdTurn        chan struct{}
	turnActive      chan struct{}
	signalCh        chan ateenvv1alpha.Signal
	handler         func(call recordedProcessCall, env coreagentwire.Envelope) (stdout, stderr []byte, exitCode int32)
}

func newFakeProcessServer() *fakeProcessServer {
	return &fakeProcessServer{
		stdinByProc: make(map[string][]byte),
		stdinClosed: make(map[string]chan struct{}),
		signalCh:    make(chan ateenvv1alpha.Signal, 8),
	}
}

func incomingTargetActor(ctx context.Context) string {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return ""
	}
	vals := md.Get(axTargetActorHeader)
	if len(vals) == 0 {
		return ""
	}
	return vals[0]
}

func peerCommonName(ctx context.Context) string {
	p, ok := peer.FromContext(ctx)
	if !ok || p.AuthInfo == nil {
		return ""
	}
	tlsInfo, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok || len(tlsInfo.State.PeerCertificates) == 0 {
		return ""
	}
	return tlsInfo.State.PeerCertificates[0].Subject.CommonName
}

func (p *fakeProcessServer) StartProcess(ctx context.Context, req *ateenvv1alpha.StartProcessRequest) (*ateenvv1alpha.Process, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.nextID++
	id := fmt.Sprintf("proc-%d", p.nextID)
	envCopy := make(map[string]string, len(req.GetEnv()))
	for k, v := range req.GetEnv() {
		envCopy[k] = v
	}
	if req.GetStdin() {
		p.stdinClosed[id] = make(chan struct{})
	}
	p.calls = append(p.calls, recordedProcessCall{
		processID:   id,
		targetActor: incomingTargetActor(ctx),
		clientCN:    peerCommonName(ctx),
		command:     slices.Clone(req.GetCommand()),
		cwd:         req.GetCwd(),
		env:         envCopy,
		stdinOpen:   req.GetStdin(),
	})
	return &ateenvv1alpha.Process{
		ProcessId: id,
		Command:   slices.Clone(req.GetCommand()),
		Pid:       int32(1000 + p.nextID),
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
		if procID == "" && req.GetProcessId() != "" {
			procID = req.GetProcessId()
		}
		if len(req.GetData()) > 0 {
			_, _ = buf.Write(req.GetData())
		}
		if req.GetClose() {
			sawClose = true
		}
	}
	p.mu.Lock()
	p.stdinByProc[procID] = append(p.stdinByProc[procID], buf.Bytes()...)
	for i := range p.calls {
		if p.calls[i].processID == procID {
			p.calls[i].stdinBytes = append([]byte(nil), p.stdinByProc[procID]...)
			break
		}
	}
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
	var call recordedProcessCall
	for _, c := range p.calls {
		if c.processID == req.GetProcessId() {
			call = c
			break
		}
	}
	stdinCh := p.stdinClosed[req.GetProcessId()]
	hold := p.holdTurn
	active := p.turnActive
	dropFirst := p.dropFirstStream
	if dropFirst {
		p.dropFirstStream = false
	}
	streamHook := p.streamHook
	handler := p.handler
	p.mu.Unlock()

	if stdinCh != nil {
		select {
		case <-stdinCh:
		case <-stream.Context().Done():
			return stream.Context().Err()
		}
	}

	if streamHook != nil {
		if handled, err := streamHook(attempt, req, stream); handled {
			return err
		}
	}

	p.mu.Lock()
	call.stdinBytes = append([]byte(nil), p.stdinByProc[req.GetProcessId()]...)
	p.mu.Unlock()

	if active != nil {
		select {
		case active <- struct{}{}:
		default:
		}
	}
	if hold != nil {
		select {
		case <-hold:
		case <-stream.Context().Done():
			return stream.Context().Err()
		}
	}

	var env coreagentwire.Envelope
	if len(call.stdinBytes) > 0 {
		_ = json.Unmarshal(bytes.TrimSpace(call.stdinBytes), &env)
	}

	var stdout, stderr []byte
	var exitCode int32
	if handler != nil {
		stdout, stderr, exitCode = handler(call, env)
	} else {
		stdout = mustEncodeCoreAgentLines(
			coreagentwire.Event{Type: coreagentwire.TypeInit, Session: env.Session, Model: "model-default"},
			coreagentwire.Event{Type: coreagentwire.TypeEvent, Event: json.RawMessage(`{"turn":"ok"}`)},
			coreagentwire.Event{Type: coreagentwire.TypeResult, Text: "answer: " + env.Message},
		)
	}

	offset := int(req.GetStdoutOffset())
	if offset < len(stdout) {
		chunk := stdout[offset:]
		if dropFirst && len(chunk) > 8 {
			if err := stream.Send(&ateenvv1alpha.ProcessOutput{
				Output: &ateenvv1alpha.ProcessOutput_Stdout{Stdout: chunk[:8]},
			}); err != nil {
				return err
			}
			return status.Error(codes.Unavailable, "transient router disconnect")
		}
		if err := stream.Send(&ateenvv1alpha.ProcessOutput{
			Output: &ateenvv1alpha.ProcessOutput_Stdout{Stdout: chunk},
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
	p.getProcessCalls++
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

func (p *fakeProcessServer) SignalProcess(_ context.Context, req *ateenvv1alpha.SignalProcessRequest) (*ateenvv1alpha.Process, error) {
	p.mu.Lock()
	p.signals = append(p.signals, req.GetSignal())
	p.mu.Unlock()
	select {
	case p.signalCh <- req.GetSignal():
	default:
	}
	return &ateenvv1alpha.Process{
		ProcessId: req.GetProcessId(),
		State:     ateenvv1alpha.ProcessState_PROCESS_STATE_EXITED,
		ExitCode:  143,
	}, nil
}

func mustEncodeCoreAgentLines(events ...coreagentwire.Event) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, ev := range events {
		if err := enc.Encode(ev); err != nil {
			panic(err)
		}
	}
	return buf.Bytes()
}

type testMTLSBundle struct {
	caFile      string
	clientFile  string
	serverTLS   *tls.Config
	serverDNS   string
	caCert      *x509.Certificate
	caKey       *ecdsa.PrivateKey
}

func newTestMTLSBundle(t *testing.T, serverDNS, initialClientCN string) *testMTLSBundle {
	t.Helper()
	dir := t.TempDir()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ca key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ate-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create ca cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse ca cert: %v", err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caFile := filepath.Join(dir, "trust-bundle.pem")
	if err := os.WriteFile(caFile, caPEM, 0o600); err != nil {
		t.Fatalf("write caFile: %v", err)
	}

	b := &testMTLSBundle{
		caFile:     caFile,
		clientFile: filepath.Join(dir, "credential-bundle.pem"),
		serverDNS:  serverDNS,
		caCert:     caCert,
		caKey:      caKey,
	}

	srvCert := b.signCert(t, serverDNS, []string{serverDNS}, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
	clientPool := x509.NewCertPool()
	clientPool.AddCert(caCert)
	b.serverTLS = &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{srvCert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    clientPool,
	}
	b.writeClientCert(t, initialClientCN)
	return b
}

func (b *testMTLSBundle) signCert(t *testing.T, cn string, dnsNames []string, usages []x509.ExtKeyUsage) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     dnsNames,
		ExtKeyUsage:  usages,
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, b.caCert, &key.PublicKey, b.caKey)
	if err != nil {
		t.Fatalf("sign cert: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("X509KeyPair: %v", err)
	}
	return pair
}

func (b *testMTLSBundle) writeClientCert(t *testing.T, cn string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate client key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, b.caCert, &key.PublicKey, b.caKey)
	if err != nil {
		t.Fatalf("sign client cert: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal client key: %v", err)
	}
	bundle := append(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})...,
	)
	if err := os.WriteFile(b.clientFile, bundle, 0o600); err != nil {
		t.Fatalf("write clientFile: %v", err)
	}
}

func startTestAXAndRouter(t *testing.T, mtls *testMTLSBundle) (*fakeAXServer, string, *fakeProcessServer, string) {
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
	var routerOpts []grpc.ServerOption
	if mtls != nil {
		routerOpts = append(routerOpts, grpc.Creds(credentials.NewTLS(mtls.serverTLS)))
	}
	routerSrv := grpc.NewServer(routerOpts...)
	fakeProc := newFakeProcessServer()
	ateenvv1alpha.RegisterProcessServiceServer(routerSrv, fakeProc)
	go func() { _ = routerSrv.Serve(routerLis) }()
	t.Cleanup(routerSrv.Stop)

	return fakeAX, axLis.Addr().String(), fakeProc, routerLis.Addr().String()
}

func newTestAXExec(t *testing.T, axAddr, routerAddr string, mtls *testMTLSBundle) *axExecutor {
	t.Helper()
	return newTestAXExecWithConfig(t, axAddr, routerAddr, mtls, nil)
}

func newTestAXExecWithConfig(t *testing.T, axAddr, routerAddr string, mtls *testMTLSBundle, mutate func(*Config)) *axExecutor {
	t.Helper()
	cfg := Config{
		Executor:           ExecutorAX,
		APIModel:           "model-default",
		AXServerAddr:       axAddr,
		AtenetRouterAddr:   routerAddr,
		AXAtespace:         "default",
		AXDefaultTask:      "platform-agent",
		PlatformAgentName:  "platform-agent",
		PodNamespace:       "kubeagents-system",
		AXAgentGatewayName: DefaultAXAgentGatewayName,
		AXAgentImage:       "us-central1-docker.pkg.dev/demo/ax-kube-agent:test",
		AXTaskCPU:          "500m",
		AXTaskMemory:       "1Gi",
		GKEProjectID:       "demo-proj",
		GKEClusterName:     "kage-management",
		GKELocation:        "us-central1",
		GitHubOrg:          "demo-org",
		AtenetInsecure:     mtls == nil,
	}
	if mtls != nil {
		cfg.AtenetCAFile = mtls.caFile
		cfg.AtenetCertFile = mtls.clientFile
		cfg.AtenetServerName = mtls.serverDNS
	}
	if mutate != nil {
		mutate(&cfg)
	}
	exec, err := newAXExecutor(cfg)
	if err != nil {
		t.Fatalf("newAXExecutor: %v", err)
	}
	exec.client.SetTiming(5*time.Millisecond, 20*time.Millisecond, 5*time.Millisecond, 20*time.Millisecond, 5*time.Millisecond)
	t.Cleanup(func() { _ = exec.Close() })
	return exec
}

func TestRouteClusterAgentPrompt(t *testing.T) {
	tests := []struct {
		name      string
		prompt    string
		wantTask  string
		wantClean string
		wantErr   bool
	}{
		{
			name:      "default task",
			prompt:    "list nodes",
			wantTask:  "platform-agent",
			wantClean: "list nodes",
		},
		{
			name:      "cluster agent prefix",
			prompt:    "@cluster-agent-042 check crashloop pods",
			wantTask:  "cluster-agent-042",
			wantClean: "check crashloop pods",
		},
		{
			name:    "empty after prefix",
			prompt:  "@cluster-agent-042   ",
			wantErr: true,
		},
		{
			name:    "malformed prefix",
			prompt:  "@cluster-agent-!bad check",
			wantErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			task, clean, err := RouteClusterAgentPrompt("platform-agent", tc.prompt)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got (%q, %q)", task, clean)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if task != tc.wantTask || clean != tc.wantClean {
				t.Fatalf("got (%q, %q), want (%q, %q)", task, clean, tc.wantTask, tc.wantClean)
			}
		})
	}
}

func TestAX_LazyCreateSingleContainerTaskAndGateway(t *testing.T) {
	fakeAX, axAddr, fakeProc, routerAddr := startTestAXAndRouter(t, nil)
	exec := newTestAXExec(t, axAddr, routerAddr, nil)

	ans, err := exec.RunTurn(context.Background(), "a2a-sess-1", "check nodes")
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if ans != "answer: check nodes" {
		t.Fatalf("answer = %q, want %q", ans, "answer: check nodes")
	}

	fakeAX.mu.Lock()
	createdGWs := slices.Clone(fakeAX.createdGateways)
	createdTasks := slices.Clone(fakeAX.createdTasks)
	suspendCount := fakeAX.suspendCalls["default/platform-agent"]
	fakeAX.mu.Unlock()

	if len(createdGWs) != 1 {
		t.Fatalf("createdGateways = %d, want 1", len(createdGWs))
	}
	gw := createdGWs[0]
	if gw.GetMetadata().GetName() != DefaultAXAgentGatewayName {
		t.Fatalf("gateway name = %q, want %q", gw.GetMetadata().GetName(), DefaultAXAgentGatewayName)
	}
	egress := gw.GetSpec().GetEgress()
	if len(egress) != 3 {
		t.Fatalf("gateway egress rules = %d, want 3", len(egress))
	}
	if egress[0].GetHttp() == nil || !slices.Contains(egress[0].GetHttp().GetHostnames(), "inference-gateway.kubeagents-system.svc.cluster.local") {
		t.Errorf("egress[0] = %+v, want inference-gateway HTTP rule", egress[0])
	}
	kpJWT := egress[1].GetHttps().GetEffects().GetReplaceHeaders()[0].GetActorJwt()
	if !slices.Equal(kpJWT.GetAudiences(), []string{"https://platform-agent-kube-proxy.kubeagents-system.svc:8443"}) {
		t.Errorf("kube-proxy JWT audiences = %v", kpJWT.GetAudiences())
	}
	cpJWT := egress[2].GetHttps().GetEffects().GetReplaceHeaders()[0].GetActorJwt()
	if !slices.Equal(cpJWT.GetAudiences(), []string{credentialProxyAudienceID}) {
		t.Errorf("credential-proxy JWT audiences = %v", cpJWT.GetAudiences())
	}

	if len(createdTasks) != 1 {
		t.Fatalf("createdTasks = %d, want 1", len(createdTasks))
	}
	task := createdTasks[0]
	if len(task.GetSpec().GetCommands()) != 0 {
		t.Errorf("task commands = %v, want empty", task.GetSpec().GetCommands())
	}
	if task.GetSpec().GetGateway().GetName() != DefaultAXAgentGatewayName {
		t.Errorf("task gateway = %q, want %q", task.GetSpec().GetGateway().GetName(), DefaultAXAgentGatewayName)
	}
	envMap := map[string]string{}
	for _, ev := range task.GetSpec().GetEnv() {
		envMap[ev.GetName()] = ev.GetValue()
	}
	wantTaskEnv := map[string]string{
		"GOOGLE_GEMINI_BASE_URL":      "http://inference-gateway.kubeagents-system.svc.cluster.local",
		"KUBE_PROXY_URL":              "https://platform-agent-kube-proxy.kubeagents-system.svc:8443",
		"KUBE_PROXY_CA_FILE":          axEgressCAPath,
		"CREDENTIAL_PROXY_URL":        "https://platform-agent-credential-proxy.kubeagents-system.svc:8767",
		"CREDENTIAL_PROXY_CA_FILE":    axEgressCAPath,
		"CREDENTIAL_PROXY_TOKEN_FILE": axTokenFile,
		"SSL_CERT_FILE":               axEgressCAPath,
		"HOME":                        "/home/agent",
		"PLATFORM_AGENT_HOME":         "/opt/data",
		"GKE_PROJECT_ID":              "demo-proj",
		"GKE_CLUSTER_NAME":            "kage-management",
		"GKE_LOCATION":                "us-central1",
		"GITHUB_ORG":                  "demo-org",
	}
	for k, want := range wantTaskEnv {
		if got := envMap[k]; got != want {
			t.Errorf("task env %s = %q, want %q", k, got, want)
		}
	}

	fakeProc.mu.Lock()
	calls := slices.Clone(fakeProc.calls)
	fakeProc.mu.Unlock()
	if len(calls) != 1 {
		t.Fatalf("process calls = %d, want 1", len(calls))
	}
	call := calls[0]
	wantCmd := []string{
		axCoreAgentBinary,
		"--model", "model-default",
		"--persona-dir", axPlatformPersonaDir,
		"--persona-required",
	}
	if !slices.Equal(call.command, wantCmd) {
		t.Errorf("command = %v, want %v", call.command, wantCmd)
	}
	if call.cwd != axDefaultWorkdir {
		t.Errorf("cwd = %q, want %q", call.cwd, axDefaultWorkdir)
	}
	if call.env["HERMES_SESSION_ID"] != "a2a-sess-1" {
		t.Errorf("HERMES_SESSION_ID = %q, want a2a-sess-1", call.env["HERMES_SESSION_ID"])
	}
	if !strings.HasSuffix(string(call.stdinBytes), "\n") {
		t.Errorf("stdin must end with newline")
	}
	var sent coreagentwire.Envelope
	if err := json.Unmarshal(bytes.TrimSpace(call.stdinBytes), &sent); err != nil {
		t.Fatalf("unmarshal sent envelope: %v", err)
	}
	if sent.Message != "check nodes" || sent.Session != "a2a-sess-1" {
		t.Errorf("envelope = %+v", sent)
	}
	if !sent.Policy.AnyShellCommand {
		t.Errorf("expected AnyShellCommand=true")
	}
	if !slices.Contains(sent.Policy.Tools, "bash") || !slices.Contains(sent.Policy.Tools, "read_file") {
		t.Errorf("expected bash and read_file in policy tools, got %v", sent.Policy.Tools)
	}
	if slices.Contains(sent.Policy.Tools, "write_file") {
		t.Errorf("write_file must not be enabled with AnyShellCommand")
	}
	if suspendCount != 1 {
		t.Errorf("suspendCount = %d, want 1", suspendCount)
	}
}

func TestAX_HistoryPersistenceAcrossReplicasAndCompactionBoundary(t *testing.T) {
	_, natsURL := startServer(t)
	nc, err := nats.Connect(natsURL)
	if err != nil {
		t.Fatalf("nats.Connect: %v", err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatalf("jetstream.New: %v", err)
	}
	kv, err := js.KeyValue(context.Background(), "runtime-state")
	if err != nil {
		t.Fatalf("js.KeyValue: %v", err)
	}

	_, axAddr, fakeProc, routerAddr := startTestAXAndRouter(t, nil)
	replica1 := newTestAXExec(t, axAddr, routerAddr, nil)
	replica2 := newTestAXExec(t, axAddr, routerAddr, nil)
	replica1.setHistoryKV(kv)
	replica2.setHistoryKV(kv)

	var seenHistories [][]json.RawMessage
	turnNum := 0
	fakeProc.handler = func(_ recordedProcessCall, env coreagentwire.Envelope) ([]byte, []byte, int32) {
		turnNum++
		seenHistories = append(seenHistories, cloneRawMessages(env.History))
		switch turnNum {
		case 1:
			return mustEncodeCoreAgentLines(
				coreagentwire.Event{Type: coreagentwire.TypeInit, Session: env.Session, Model: "model-default"},
				coreagentwire.Event{Type: coreagentwire.TypeEvent, Event: json.RawMessage(`{"id":"ev1"}`)},
				coreagentwire.Event{Type: coreagentwire.TypeEvent, Event: json.RawMessage(`{"id":"ev2"}`)},
				coreagentwire.Event{Type: coreagentwire.TypeResult, Text: "turn-1"},
			), nil, 0
		case 2:
			return mustEncodeCoreAgentLines(
				coreagentwire.Event{Type: coreagentwire.TypeInit, Session: env.Session, Model: "model-default"},
				coreagentwire.Event{Type: coreagentwire.TypeEvent, Event: json.RawMessage(`{"id":"ev3"}`)},
				coreagentwire.Event{Type: coreagentwire.TypeEvent, Event: json.RawMessage(`{"id":"summary","customMetadata":{"compaction":"summary"}}`)},
				coreagentwire.Event{Type: coreagentwire.TypeEvent, Event: json.RawMessage(`{"id":"ev4"}`)},
				coreagentwire.Event{Type: coreagentwire.TypeResult, Text: "turn-2"},
			), nil, 0
		default:
			return mustEncodeCoreAgentLines(
				coreagentwire.Event{Type: coreagentwire.TypeInit, Session: env.Session, Model: "model-default"},
				coreagentwire.Event{Type: coreagentwire.TypeEvent, Event: json.RawMessage(`{"id":"ev5-discarded"}`)},
				coreagentwire.Event{Type: coreagentwire.TypeResult, Failed: true, Error: "provider error"},
			), nil, 1
		}
	}

	const sessionID = "a2a-replica-session"
	if got, err := replica1.RunTurn(context.Background(), sessionID, "first"); err != nil || got != "turn-1" {
		t.Fatalf("turn 1 = (%q, %v), want (turn-1, nil)", got, err)
	}

	// Verify KV value is gzip-compressed under ax-history.<sessionID>.
	entry, err := kv.Get(context.Background(), axHistoryKVPrefix+sessionID)
	if err != nil {
		t.Fatalf("kv.Get: %v", err)
	}
	rawKV := entry.Value()
	if len(rawKV) < 2 || rawKV[0] != 0x1f || rawKV[1] != 0x8b {
		t.Fatalf("expected gzip magic bytes in KV entry, got %x", rawKV[:min(4, len(rawKV))])
	}

	// Turn 2 runs on replica 2 and receives turn 1's history from NATS KV.
	if got, err := replica2.RunTurn(context.Background(), sessionID, "second"); err != nil || got != "turn-2" {
		t.Fatalf("turn 2 = (%q, %v), want (turn-2, nil)", got, err)
	}

	// Turn 3 runs on replica 1, sees only events from the compaction summary onward, and fails.
	if _, err := replica1.RunTurn(context.Background(), sessionID, "third"); err == nil || !strings.Contains(err.Error(), "provider error") {
		t.Fatalf("turn 3 err = %v, want provider error", err)
	}

	if len(seenHistories) != 3 {
		t.Fatalf("seenHistories = %d, want 3", len(seenHistories))
	}
	if len(seenHistories[0]) != 0 {
		t.Errorf("turn 1 history len = %d, want 0", len(seenHistories[0]))
	}
	if len(seenHistories[1]) != 2 || string(seenHistories[1][0]) != `{"id":"ev1"}` || string(seenHistories[1][1]) != `{"id":"ev2"}` {
		t.Errorf("turn 2 history = %s, want [ev1 ev2]", seenHistories[1])
	}
	if len(seenHistories[2]) != 2 || !coreagentwire.IsHistoryBoundary(seenHistories[2][0]) || string(seenHistories[2][1]) != `{"id":"ev4"}` {
		t.Errorf("turn 3 history = %s, want [summary ev4]", seenHistories[2])
	}

	// Failed turn 3 must not alter persisted history.
	persisted, err := replica2.loadHistory(context.Background(), sessionID)
	if err != nil {
		t.Fatalf("loadHistory: %v", err)
	}
	if len(persisted) != 2 || string(persisted[1]) != `{"id":"ev4"}` {
		t.Errorf("persisted history after failed turn = %s, want [summary ev4]", persisted)
	}
}

func TestAX_ResumeBackoffAndStreamReconnect(t *testing.T) {
	fakeAX, axAddr, fakeProc, routerAddr := startTestAXAndRouter(t, nil)
	fakeAX.resumeFailures = 2
	fakeProc.dropFirstStream = true

	exec := newTestAXExec(t, axAddr, routerAddr, nil)
	ans, err := exec.RunTurn(context.Background(), "a2a-reconnect", "hello world")
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if ans != "answer: hello world" {
		t.Fatalf("answer = %q, want %q", ans, "answer: hello world")
	}

	fakeAX.mu.Lock()
	resumes := fakeAX.resumeCalls["default/platform-agent"]
	fakeAX.mu.Unlock()
	if resumes != 3 {
		t.Errorf("resumeCalls = %d, want 3", resumes)
	}
	fakeProc.mu.Lock()
	reqs := len(fakeProc.streamRequests)
	fakeProc.mu.Unlock()
	if reqs < 2 {
		t.Errorf("streamRequests = %d, want >= 2", reqs)
	}
}

func TestAX_StreamReconnectOnHTTP2ResetAndZeroOutput(t *testing.T) {
	_, axAddr, fakeProc, routerAddr := startTestAXAndRouter(t, nil)

	fullStdout := mustEncodeCoreAgentLines(
		coreagentwire.Event{Type: coreagentwire.TypeInit, Session: "a2a-reset", Model: "model-default"},
		coreagentwire.Event{Type: coreagentwire.TypeResult, Text: "answer after long turn"},
	)
	fullStderr := []byte("stderr-chunk-1\nstderr-chunk-2\n")
	const splitStdout = 10
	const splitStderr = 7

	resetCodes := []codes.Code{
		codes.Internal,
		codes.Unknown,
		codes.Canceled,
		codes.Internal,
		codes.Unknown,
		codes.Canceled,
		codes.Internal,
	}

	fakeProc.getProcessHook = func(req *ateenvv1alpha.GetProcessRequest) (*ateenvv1alpha.Process, error) {
		return &ateenvv1alpha.Process{
			ProcessId: req.GetProcessId(),
			State:     ateenvv1alpha.ProcessState_PROCESS_STATE_RUNNING,
		}, nil
	}

	fakeProc.streamHook = func(attempt int, req *ateenvv1alpha.StreamProcessOutputRequest, stream grpc.ServerStreamingServer[ateenvv1alpha.ProcessOutput]) (bool, error) {
		if attempt == 1 {
			if err := stream.Send(&ateenvv1alpha.ProcessOutput{
				Output: &ateenvv1alpha.ProcessOutput_Stdout{Stdout: fullStdout[:splitStdout]},
			}); err != nil {
				return true, err
			}
			if err := stream.Send(&ateenvv1alpha.ProcessOutput{
				Output: &ateenvv1alpha.ProcessOutput_Stderr{Stderr: fullStderr[:splitStderr]},
			}); err != nil {
				return true, err
			}
			return true, status.Error(resetCodes[0], "envoy route timeout reset")
		}
		if req.GetStdoutOffset() != splitStdout || req.GetStderrOffset() != splitStderr {
			return true, status.Errorf(codes.InvalidArgument, "unexpected offsets stdout=%d stderr=%d", req.GetStdoutOffset(), req.GetStderrOffset())
		}
		if attempt <= len(resetCodes) {
			return true, status.Error(resetCodes[attempt-1], "silent turn route timeout reset")
		}
		if err := stream.Send(&ateenvv1alpha.ProcessOutput{
			Output: &ateenvv1alpha.ProcessOutput_Stdout{Stdout: fullStdout[splitStdout:]},
		}); err != nil {
			return true, err
		}
		if err := stream.Send(&ateenvv1alpha.ProcessOutput{
			Output: &ateenvv1alpha.ProcessOutput_Stderr{Stderr: fullStderr[splitStderr:]},
		}); err != nil {
			return true, err
		}
		return true, stream.Send(&ateenvv1alpha.ProcessOutput{
			Output: &ateenvv1alpha.ProcessOutput_Exit{
				Exit: &ateenvv1alpha.Process{
					ProcessId: req.GetProcessId(),
					State:     ateenvv1alpha.ProcessState_PROCESS_STATE_EXITED,
					ExitCode:  0,
				},
			},
		})
	}

	exec := newTestAXExec(t, axAddr, routerAddr, nil)
	ans, err := exec.RunTurn(context.Background(), "a2a-reset", "long silent turn")
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if ans != "answer after long turn" {
		t.Fatalf("answer = %q, want %q", ans, "answer after long turn")
	}

	fakeProc.mu.Lock()
	streamCount := len(fakeProc.streamRequests)
	getProcCount := fakeProc.getProcessCalls
	fakeProc.mu.Unlock()
	if streamCount != len(resetCodes)+1 {
		t.Errorf("streamRequests = %d, want %d", streamCount, len(resetCodes)+1)
	}
	if getProcCount != len(resetCodes) {
		t.Errorf("getProcessCalls = %d, want %d", getProcCount, len(resetCodes))
	}
}

func TestAX_StreamReconnectCapAndNotFoundStop(t *testing.T) {
	t.Run("caps repeated stream and GetProcess failures", func(t *testing.T) {
		_, axAddr, fakeProc, routerAddr := startTestAXAndRouter(t, nil)
		fakeProc.streamHook = func(_ int, _ *ateenvv1alpha.StreamProcessOutputRequest, _ grpc.ServerStreamingServer[ateenvv1alpha.ProcessOutput]) (bool, error) {
			return true, status.Error(codes.Internal, "broken stream")
		}
		fakeProc.getProcessHook = func(_ *ateenvv1alpha.GetProcessRequest) (*ateenvv1alpha.Process, error) {
			return nil, status.Error(codes.Unavailable, "router unavailable")
		}

		exec := newTestAXExec(t, axAddr, routerAddr, nil)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, err := exec.RunTurn(ctx, "a2a-cap", "hello")
		if err == nil {
			t.Fatal("expected error when stream and GetProcess repeatedly fail")
		}
		if !strings.Contains(err.Error(), "broken stream") {
			t.Errorf("err = %v, want broken stream", err)
		}

		fakeProc.mu.Lock()
		streamCount := len(fakeProc.streamRequests)
		getProcCount := fakeProc.getProcessCalls
		fakeProc.mu.Unlock()
		if streamCount != axMaxStreamReconnectErrors+1 {
			t.Errorf("streamRequests = %d, want %d", streamCount, axMaxStreamReconnectErrors+1)
		}
		if getProcCount != axMaxStreamReconnectErrors+1 {
			t.Errorf("getProcessCalls = %d, want %d", getProcCount, axMaxStreamReconnectErrors+1)
		}
	})

	t.Run("stops immediately when GetProcess returns NotFound", func(t *testing.T) {
		_, axAddr, fakeProc, routerAddr := startTestAXAndRouter(t, nil)
		fakeProc.streamHook = func(_ int, _ *ateenvv1alpha.StreamProcessOutputRequest, _ grpc.ServerStreamingServer[ateenvv1alpha.ProcessOutput]) (bool, error) {
			return true, status.Error(codes.Internal, "stream reset")
		}
		fakeProc.getProcessHook = func(req *ateenvv1alpha.GetProcessRequest) (*ateenvv1alpha.Process, error) {
			return nil, status.Errorf(codes.NotFound, "process %s not found", req.GetProcessId())
		}

		exec := newTestAXExec(t, axAddr, routerAddr, nil)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, err := exec.RunTurn(ctx, "a2a-notfound", "hello")
		if err == nil {
			t.Fatal("expected error when GetProcess returns NotFound")
		}

		fakeProc.mu.Lock()
		streamCount := len(fakeProc.streamRequests)
		getProcCount := fakeProc.getProcessCalls
		fakeProc.mu.Unlock()
		if streamCount != 1 {
			t.Errorf("streamRequests = %d, want 1", streamCount)
		}
		if getProcCount != 1 {
			t.Errorf("getProcessCalls = %d, want 1", getProcCount)
		}
	})
}

func TestAX_CancelDuringStreamErrorDoesNotRetry(t *testing.T) {
	_, axAddr, fakeProc, routerAddr := startTestAXAndRouter(t, nil)
	started := make(chan struct{}, 1)
	fakeProc.streamHook = func(_ int, _ *ateenvv1alpha.StreamProcessOutputRequest, stream grpc.ServerStreamingServer[ateenvv1alpha.ProcessOutput]) (bool, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-stream.Context().Done()
		return true, status.Error(codes.Internal, "stream reset during cancel")
	}

	exec := newTestAXExec(t, axAddr, routerAddr, nil)
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := exec.RunTurn(ctx, "a2a-cancel-stream", "long turn")
		errCh <- err
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for stream to start")
	}
	cancel()

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected error on canceled turn")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for RunTurn to return after cancel")
	}

	select {
	case sig := <-fakeProc.signalCh:
		if sig != ateenvv1alpha.Signal_SIGNAL_TERM {
			t.Fatalf("signal = %v, want SIGNAL_TERM", sig)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for SIGNAL_TERM")
	}

	fakeProc.mu.Lock()
	streamCount := len(fakeProc.streamRequests)
	getProcCount := fakeProc.getProcessCalls
	fakeProc.mu.Unlock()
	if streamCount != 1 {
		t.Errorf("streamRequests = %d, want 1", streamCount)
	}
	if getProcCount != 0 {
		t.Errorf("getProcessCalls = %d, want 0", getProcCount)
	}
}

func TestAX_CancelSignalsProcessAndSuspends(t *testing.T) {
	fakeAX, axAddr, fakeProc, routerAddr := startTestAXAndRouter(t, nil)
	fakeProc.holdTurn = make(chan struct{})
	fakeProc.turnActive = make(chan struct{}, 1)

	exec := newTestAXExec(t, axAddr, routerAddr, nil)
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := exec.RunTurn(ctx, "a2a-cancel", "long turn")
		errCh <- err
	}()

	select {
	case <-fakeProc.turnActive:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for turn to start")
	}
	cancel()

	select {
	case sig := <-fakeProc.signalCh:
		if sig != ateenvv1alpha.Signal_SIGNAL_TERM {
			t.Fatalf("signal = %v, want SIGNAL_TERM", sig)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for SIGNAL_TERM")
	}
	if err := <-errCh; err == nil {
		t.Fatal("expected error from canceled turn")
	}
	select {
	case key := <-fakeAX.suspendNotified:
		if key != "default/platform-agent" {
			t.Fatalf("suspended = %q, want default/platform-agent", key)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for task suspension")
	}
}

func TestAX_MutualTLSOverAtenetRouter(t *testing.T) {
	mtls := newTestMTLSBundle(t, "atenet-router.ate-system.svc", "spiffe-bridge-1")
	_, axAddr, fakeProc, routerAddr := startTestAXAndRouter(t, mtls)
	exec := newTestAXExec(t, axAddr, routerAddr, mtls)

	ans, err := exec.RunTurn(context.Background(), "a2a-mtls", "ping")
	if err != nil {
		t.Fatalf("RunTurn(mTLS): %v", err)
	}
	if ans != "answer: ping" {
		t.Fatalf("answer = %q, want %q", ans, "answer: ping")
	}
	fakeProc.mu.Lock()
	cn := fakeProc.calls[0].clientCN
	fakeProc.mu.Unlock()
	if cn != "spiffe-bridge-1" {
		t.Fatalf("clientCN = %q, want spiffe-bridge-1", cn)
	}
}

func TestAX_EndToEndBridgeNoRouteLostNote(t *testing.T) {
	_, natsURL := startServer(t)
	_, axAddr, _, routerAddr := startTestAXAndRouter(t, nil)

	cfg := Config{
		NATSURL:            natsURL,
		Profile:            "platform",
		Executor:           ExecutorAX,
		APIModel:           "model-default",
		RouteURL:           "http://127.0.0.1:1/route",
		RouteKey:           "dummy-route-key",
		AXServerAddr:       axAddr,
		AtenetRouterAddr:   routerAddr,
		AtenetInsecure:     true,
		AXAtespace:         "default",
		AXDefaultTask:      "platform-agent",
		PlatformAgentName:  "platform-agent",
		PodNamespace:       "kubeagents-system",
		AXAgentGatewayName: DefaultAXAgentGatewayName,
		AXAgentImage:       "us-central1-docker.pkg.dev/demo/ax-kube-agent:test",
		Scope:              capability.NamespaceScope(""),
		CapabilityOptional: true,
	}
	_, stop := startBridgeConfig(t, cfg, func(b *Bridge) {
		b.axExec.client.SetTiming(5*time.Millisecond, 0, 5*time.Millisecond, 0, 5*time.Millisecond)
	})
	defer stop()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := lib.Connect(ctx, natsURL)
	if err != nil {
		t.Fatalf("lib.Connect: %v", err)
	}
	defer c.Close()

	const taskID = "ax-e2e-task-1"
	submit(t, c, taskID, "hello ax")

	var got *lib.Task
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		task, err := c.TasksGet(ctx, "platform", taskID)
		if err == nil && task.Final {
			got = task
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if got == nil {
		t.Fatalf("timed out waiting for terminal task %s", taskID)
	}
	if got.State != lib.StateCompleted {
		t.Fatalf("task state = %s, want completed", got.State)
	}
	answer := taskResultText(got)
	if answer != "answer: hello ax" {
		t.Fatalf("answer = %q, want %q", answer, "answer: hello ax")
	}
	if strings.Contains(answer, routeLostNote) {
		t.Fatalf("AX mode answer must not contain routeLostNote: %q", answer)
	}
}

func taskResultText(task *lib.Task) string {
	var parts []string
	for _, art := range task.Artifacts {
		if art.Name != lib.ArtifactResult {
			continue
		}
		for _, p := range art.Parts {
			if p.Kind == "text" {
				parts = append(parts, p.Text)
			}
		}
	}
	return strings.Join(parts, "")
}

func TestAX_RejectsUnknownTaskMode(t *testing.T) {
	_, axAddr, _, routerAddr := startTestAXAndRouter(t, nil)
	_, err := newAXExecutor(Config{
		Executor:         ExecutorAX,
		AXServerAddr:     axAddr,
		AtenetRouterAddr: routerAddr,
		AtenetInsecure:   true,
		AXTaskMode:       "invalid-mode",
	})
	if err == nil || !strings.Contains(err.Error(), "AXTaskMode") {
		t.Fatalf("newAXExecutor(invalid-mode) err = %v, want unknown AXTaskMode error", err)
	}
}

func TestAX_SessionModeIsolatesSessionsAndReusesTask(t *testing.T) {
	fakeAX, axAddr, fakeProc, routerAddr := startTestAXAndRouter(t, nil)
	exec := newTestAXExecWithConfig(t, axAddr, routerAddr, nil, func(cfg *Config) {
		cfg.AXTaskMode = AXTaskModeSession
		cfg.AXSessionTTL = time.Hour
	})

	const (
		sess1 = "conv-alpha-123"
		sess2 = "conv-beta-456"
	)
	task1 := sessionTaskName("platform-agent", sess1)
	task2 := sessionTaskName("platform-agent", sess2)
	if task1 == task2 {
		t.Fatalf("expected distinct session task names, got %q", task1)
	}
	if !strings.HasPrefix(task1, "platform-agent-s-") || !strings.HasPrefix(task2, "platform-agent-s-") {
		t.Fatalf("unexpected session task names: %q, %q", task1, task2)
	}
	if len(task1) > 63 || len(task2) > 63 {
		t.Fatalf("session task name exceeds 63 chars: %d, %d", len(task1), len(task2))
	}

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		ans, err := exec.RunTurn(context.Background(), sess1, "turn 1 alpha")
		if err != nil {
			errs <- err
			return
		}
		if ans != "answer: turn 1 alpha" {
			errs <- fmt.Errorf("sess1 answer = %q", ans)
		}
	}()
	go func() {
		defer wg.Done()
		ans, err := exec.RunTurn(context.Background(), sess2, "turn 1 beta")
		if err != nil {
			errs <- err
			return
		}
		if ans != "answer: turn 1 beta" {
			errs <- fmt.Errorf("sess2 answer = %q", ans)
		}
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent session turn failed: %v", err)
	}

	fakeAX.mu.Lock()
	if len(fakeAX.createdTasks) != 2 {
		t.Fatalf("createdTasks = %d, want 2", len(fakeAX.createdTasks))
	}
	createdByName := map[string]*axv1alpha1.Task{}
	for _, ct := range fakeAX.createdTasks {
		createdByName[ct.GetMetadata().GetName()] = ct
	}
	t1 := createdByName[task1]
	t2 := createdByName[task2]
	susp1 := fakeAX.suspendCalls["default/"+task1]
	susp2 := fakeAX.suspendCalls["default/"+task2]
	fakeAX.mu.Unlock()

	if t1 == nil || t2 == nil {
		t.Fatalf("missing created session tasks: got %v", createdByName)
	}
	if !proto.Equal(t1.GetSpec().GetProfile(), t2.GetSpec().GetProfile()) {
		t.Errorf("session tasks must share identical Profile: %+v vs %+v", t1.GetSpec().GetProfile(), t2.GetSpec().GetProfile())
	}
	if t1.GetSpec().GetSessionId() != sess1 || t2.GetSpec().GetSessionId() != sess2 {
		t.Errorf("Spec.SessionId = (%q, %q), want (%q, %q)", t1.GetSpec().GetSessionId(), t2.GetSpec().GetSessionId(), sess1, sess2)
	}
	for _, tc := range []struct {
		task      *axv1alpha1.Task
		sessionID string
	}{
		{t1, sess1},
		{t2, sess2},
	} {
		labels := tc.task.GetMetadata().GetLabels()
		if labels[axLabelManagedBy] != axLabelManagedByValue ||
			labels[axLabelTaskMode] != AXTaskModeSession ||
			labels[axLabelBaseTask] != "platform-agent" ||
			labels[axLabelSessionHash] != sessionHash(tc.sessionID) {
			t.Errorf("unexpected labels on %s: %+v", tc.task.GetMetadata().GetName(), labels)
		}
	}
	if susp1 != 1 || susp2 != 1 {
		t.Errorf("suspendCalls = (%d, %d), want (1, 1)", susp1, susp2)
	}

	// Turn 2 on sess1 must reuse task1 without recreating it.
	ans, err := exec.RunTurn(context.Background(), sess1, "turn 2 alpha")
	if err != nil {
		t.Fatalf("RunTurn(turn 2): %v", err)
	}
	if ans != "answer: turn 2 alpha" {
		t.Fatalf("turn 2 answer = %q, want %q", ans, "answer: turn 2 alpha")
	}

	fakeAX.mu.Lock()
	createdCount := len(fakeAX.createdTasks)
	resume1 := fakeAX.resumeCalls["default/"+task1]
	susp1After := fakeAX.suspendCalls["default/"+task1]
	fakeAX.mu.Unlock()
	if createdCount != 2 {
		t.Errorf("createdTasks after turn 2 = %d, want 2 (reused existing task)", createdCount)
	}
	if resume1 != 2 || susp1After != 2 {
		t.Errorf("task1 resume/suspend = (%d, %d), want (2, 2)", resume1, susp1After)
	}

	fakeProc.mu.Lock()
	defer fakeProc.mu.Unlock()
	if len(fakeProc.calls) != 3 {
		t.Fatalf("process calls = %d, want 3", len(fakeProc.calls))
	}
	if fakeProc.calls[2].targetActor != "default/"+task1 {
		t.Errorf("turn 2 targetActor = %q, want default/%s", fakeProc.calls[2].targetActor, task1)
	}
}

func TestAX_SessionModeReapsExpiredAndProtectsSharedAndActive(t *testing.T) {
	fakeAX, axAddr, _, routerAddr := startTestAXAndRouter(t, nil)
	fakeAX.listPageCap = 2 // Exercise ListTasks pagination across multiple pages.

	baseNow := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	currentNow := baseNow
	var nowMu sync.Mutex

	exec := newTestAXExecWithConfig(t, axAddr, routerAddr, nil, func(cfg *Config) {
		cfg.AXTaskMode = AXTaskModeSession
		cfg.AXSessionTTL = time.Hour
	})
	exec.nowFunc = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return currentNow
	}

	expiredSess := "sess-expired"
	freshSess := "sess-fresh"
	recentCondSess := "sess-recent-cond"
	activeSess := "sess-active"
	manualSess := "sess-manual-delete"

	expiredName := sessionTaskName("platform-agent", expiredSess)
	freshName := sessionTaskName("platform-agent", freshSess)
	recentCondName := sessionTaskName("platform-agent", recentCondSess)
	activeName := sessionTaskName("platform-agent", activeSess)
	manualName := sessionTaskName("platform-agent", manualSess)
	orphanEphName := "platform-agent-t-abcdef123456"

	oldTime := timestamppb.New(baseNow.Add(-2 * time.Hour))
	recentTime := timestamppb.New(baseNow.Add(-10 * time.Minute))

	fakeAX.mu.Lock()
	fakeAX.tasks["default/platform-agent"] = &axv1alpha1.Task{
		Metadata: &axv1alpha1.ObjectMeta{
			Atespace:   "default",
			Name:       "platform-agent",
			CreateTime: oldTime,
			UpdateTime: oldTime,
		},
		Status: &axv1alpha1.TaskStatus{State: axv1alpha1.TaskState_TASK_STATE_SUSPENDED},
	}
	fakeAX.tasks["default/cluster-agent-001"] = &axv1alpha1.Task{
		Metadata: &axv1alpha1.ObjectMeta{
			Atespace:   "default",
			Name:       "cluster-agent-001",
			CreateTime: oldTime,
			UpdateTime: oldTime,
		},
		Status: &axv1alpha1.TaskStatus{State: axv1alpha1.TaskState_TASK_STATE_SUSPENDED},
	}
	fakeAX.tasks["default/"+expiredName] = &axv1alpha1.Task{
		Metadata: &axv1alpha1.ObjectMeta{
			Atespace:   "default",
			Name:       expiredName,
			CreateTime: oldTime,
			UpdateTime: oldTime,
			Labels: map[string]string{
				axLabelManagedBy:   axLabelManagedByValue,
				axLabelTaskMode:    AXTaskModeSession,
				axLabelBaseTask:    "platform-agent",
				axLabelSessionHash: sessionHash(expiredSess),
			},
		},
		Status: &axv1alpha1.TaskStatus{State: axv1alpha1.TaskState_TASK_STATE_SUSPENDED},
	}
	fakeAX.tasks["default/"+freshName] = &axv1alpha1.Task{
		Metadata: &axv1alpha1.ObjectMeta{
			Atespace:   "default",
			Name:       freshName,
			CreateTime: recentTime,
			UpdateTime: recentTime,
			Labels: map[string]string{
				axLabelManagedBy:   axLabelManagedByValue,
				axLabelTaskMode:    AXTaskModeSession,
				axLabelBaseTask:    "platform-agent",
				axLabelSessionHash: sessionHash(freshSess),
			},
		},
		Status: &axv1alpha1.TaskStatus{State: axv1alpha1.TaskState_TASK_STATE_SUSPENDED},
	}
	fakeAX.tasks["default/"+recentCondName] = &axv1alpha1.Task{
		Metadata: &axv1alpha1.ObjectMeta{
			Atespace:   "default",
			Name:       recentCondName,
			CreateTime: oldTime,
			UpdateTime: oldTime,
			Labels: map[string]string{
				axLabelManagedBy:   axLabelManagedByValue,
				axLabelTaskMode:    AXTaskModeSession,
				axLabelBaseTask:    "platform-agent",
				axLabelSessionHash: sessionHash(recentCondSess),
			},
		},
		Status: &axv1alpha1.TaskStatus{
			State: axv1alpha1.TaskState_TASK_STATE_SUSPENDED,
			Conditions: []*axv1alpha1.Condition{
				{
					Type:       axv1alpha1.ConditionReady,
					Status:     "False",
					Reason:     "Suspended",
					UpdateTime: recentTime,
				},
			},
		},
	}
	fakeAX.tasks["default/"+activeName] = &axv1alpha1.Task{
		Metadata: &axv1alpha1.ObjectMeta{
			Atespace:   "default",
			Name:       activeName,
			CreateTime: oldTime,
			UpdateTime: oldTime,
			Labels: map[string]string{
				axLabelManagedBy:   axLabelManagedByValue,
				axLabelTaskMode:    AXTaskModeSession,
				axLabelBaseTask:    "platform-agent",
				axLabelSessionHash: sessionHash(activeSess),
			},
		},
		Status: &axv1alpha1.TaskStatus{State: axv1alpha1.TaskState_TASK_STATE_SUSPENDED},
	}
	fakeAX.tasks["default/"+manualName] = &axv1alpha1.Task{
		Metadata: &axv1alpha1.ObjectMeta{
			Atespace:   "default",
			Name:       manualName,
			CreateTime: recentTime,
			UpdateTime: recentTime,
			Labels: map[string]string{
				axLabelManagedBy:   axLabelManagedByValue,
				axLabelTaskMode:    AXTaskModeSession,
				axLabelBaseTask:    "platform-agent",
				axLabelSessionHash: sessionHash(manualSess),
			},
		},
		Status: &axv1alpha1.TaskStatus{State: axv1alpha1.TaskState_TASK_STATE_SUSPENDED},
	}
	fakeAX.tasks["default/"+orphanEphName] = &axv1alpha1.Task{
		Metadata: &axv1alpha1.ObjectMeta{
			Atespace:   "default",
			Name:       orphanEphName,
			CreateTime: oldTime,
			UpdateTime: oldTime,
			Labels: map[string]string{
				axLabelManagedBy: axLabelManagedByValue,
				axLabelTaskMode:  AXTaskModeEphemeral,
				axLabelBaseTask:  "platform-agent",
			},
		},
		Status: &axv1alpha1.TaskStatus{State: axv1alpha1.TaskState_TASK_STATE_RUNNING},
	}
	fakeAX.mu.Unlock()

	// Mark activeName as having an in-flight turn.
	exec.client.AcquireTurn("default", activeName)

	exec.reapExpiredTasks(context.Background())

	fakeAX.mu.Lock()
	_, expiredExists := fakeAX.tasks["default/"+expiredName]
	_, orphanExists := fakeAX.tasks["default/"+orphanEphName]
	_, freshExists := fakeAX.tasks["default/"+freshName]
	_, recentCondExists := fakeAX.tasks["default/"+recentCondName]
	_, activeExists := fakeAX.tasks["default/"+activeName]
	_, sharedExists := fakeAX.tasks["default/platform-agent"]
	_, clusterExists := fakeAX.tasks["default/cluster-agent-001"]
	fakeAX.mu.Unlock()

	if expiredExists {
		t.Errorf("expired session task %s should have been reaped", expiredName)
	}
	if orphanExists {
		t.Errorf("expired orphan ephemeral task %s should have been reaped", orphanEphName)
	}
	if !freshExists {
		t.Errorf("fresh session task %s must not be reaped", freshName)
	}
	if !recentCondExists {
		t.Errorf("recently suspended session task %s must not be reaped", recentCondName)
	}
	if !activeExists {
		t.Errorf("active session task %s must not be reaped", activeName)
	}
	if !sharedExists {
		t.Errorf("shared platform-agent task must never be reaped")
	}
	if !clusterExists {
		t.Errorf("cluster-agent-001 task must never be reaped")
	}

	// Explicit DeleteSessionTask deletes existing task and ignores NotFound.
	if err := exec.DeleteSessionTask(context.Background(), manualSess); err != nil {
		t.Fatalf("DeleteSessionTask(existing): %v", err)
	}
	if err := exec.DeleteSessionTask(context.Background(), manualSess); err != nil {
		t.Fatalf("DeleteSessionTask(NotFound): %v", err)
	}
	fakeAX.mu.Lock()
	_, manualExists := fakeAX.tasks["default/"+manualName]
	fakeAX.mu.Unlock()
	if manualExists {
		t.Errorf("session task %s should have been deleted by DeleteSessionTask", manualName)
	}
}

func TestAX_EphemeralModeCreatesAndDeletesPerTurn(t *testing.T) {
	fakeAX, axAddr, _, routerAddr := startTestAXAndRouter(t, nil)
	exec := newTestAXExecWithConfig(t, axAddr, routerAddr, nil, func(cfg *Config) {
		cfg.AXTaskMode = AXTaskModeEphemeral
		cfg.AXSessionTTL = time.Hour
	})

	ans1, err := exec.RunTurn(context.Background(), "eph-sess", "first turn")
	if err != nil {
		t.Fatalf("RunTurn(1): %v", err)
	}
	if ans1 != "answer: first turn" {
		t.Fatalf("ans1 = %q, want %q", ans1, "answer: first turn")
	}

	ans2, err := exec.RunTurn(context.Background(), "eph-sess", "second turn")
	if err != nil {
		t.Fatalf("RunTurn(2): %v", err)
	}
	if ans2 != "answer: second turn" {
		t.Fatalf("ans2 = %q, want %q", ans2, "answer: second turn")
	}

	fakeAX.mu.Lock()
	defer fakeAX.mu.Unlock()
	if len(fakeAX.createdTasks) != 2 {
		t.Fatalf("createdTasks = %d, want 2", len(fakeAX.createdTasks))
	}
	name1 := fakeAX.createdTasks[0].GetMetadata().GetName()
	name2 := fakeAX.createdTasks[1].GetMetadata().GetName()
	if name1 == name2 {
		t.Fatalf("expected distinct ephemeral task names, got %q", name1)
	}
	if !strings.HasPrefix(name1, "platform-agent-t-") || !strings.HasPrefix(name2, "platform-agent-t-") {
		t.Fatalf("unexpected ephemeral task names: %q, %q", name1, name2)
	}
	for _, ct := range fakeAX.createdTasks {
		labels := ct.GetMetadata().GetLabels()
		if labels[axLabelManagedBy] != axLabelManagedByValue ||
			labels[axLabelTaskMode] != AXTaskModeEphemeral ||
			labels[axLabelBaseTask] != "platform-agent" {
			t.Errorf("unexpected ephemeral labels on %s: %+v", ct.GetMetadata().GetName(), labels)
		}
		if ct.GetSpec().GetSessionId() != "eph-sess" {
			t.Errorf("ephemeral Spec.SessionId = %q, want eph-sess", ct.GetSpec().GetSessionId())
		}
	}
	if len(fakeAX.suspendCalls) != 0 {
		t.Errorf("suspendCalls = %v, want empty in ephemeral mode", fakeAX.suspendCalls)
	}
	if fakeAX.deleteCalls["default/"+name1] != 1 || fakeAX.deleteCalls["default/"+name2] != 1 {
		t.Errorf("deleteCalls = %v, want 1 each for %s and %s", fakeAX.deleteCalls, name1, name2)
	}
	if len(fakeAX.tasks) != 0 {
		t.Errorf("remaining tasks = %d, want 0", len(fakeAX.tasks))
	}
}

func TestAX_ClusterAgentPrefixOverridesSessionAndEphemeralMode(t *testing.T) {
	for _, mode := range []string{AXTaskModeSession, AXTaskModeEphemeral} {
		t.Run(mode, func(t *testing.T) {
			fakeAX, axAddr, fakeProc, routerAddr := startTestAXAndRouter(t, nil)
			exec := newTestAXExecWithConfig(t, axAddr, routerAddr, nil, func(cfg *Config) {
				cfg.AXTaskMode = mode
				cfg.AXSessionTTL = time.Hour
			})

			ans, err := exec.RunTurn(context.Background(), "sess-override", "@cluster-agent-007 check pods")
			if err != nil {
				t.Fatalf("RunTurn(%s): %v", mode, err)
			}
			if ans != "answer: check pods" {
				t.Fatalf("ans = %q, want %q", ans, "answer: check pods")
			}

			fakeAX.mu.Lock()
			created := fakeAX.createdTasks
			susp := fakeAX.suspendCalls["default/cluster-agent-007"]
			del := fakeAX.deleteCalls["default/cluster-agent-007"]
			_, stillPresent := fakeAX.tasks["default/cluster-agent-007"]
			fakeAX.mu.Unlock()

			if len(created) != 1 || created[0].GetMetadata().GetName() != "cluster-agent-007" {
				t.Fatalf("createdTasks = %+v, want single cluster-agent-007", created)
			}
			gotLabels := created[0].GetMetadata().GetLabels()
			if gotLabels[axLabelManagedBy] != "" || gotLabels[axLabelTaskMode] != "" ||
				gotLabels[axLabelBaseTask] != "" || gotLabels[axLabelSessionHash] != "" {
				t.Errorf("cluster-agent-007 must not have bridge-managed labels: %+v", gotLabels)
			}
			if gotLabels[axLabelGatewayHash] == "" {
				t.Errorf("cluster-agent-007 should record %s label: %+v", axLabelGatewayHash, gotLabels)
			}
			if susp != 1 {
				t.Errorf("cluster-agent-007 suspendCalls = %d, want 1", susp)
			}
			if del != 0 {
				t.Errorf("cluster-agent-007 deleteCalls = %d, want 0", del)
			}
			if !stillPresent {
				t.Errorf("cluster-agent-007 must remain after turn")
			}

			fakeProc.mu.Lock()
			targetActor := fakeProc.calls[0].targetActor
			fakeProc.mu.Unlock()
			if targetActor != "default/cluster-agent-007" {
				t.Errorf("targetActor = %q, want default/cluster-agent-007", targetActor)
			}
		})
	}
}

func TestAX_ActorGrantLifecycleSuccessAndError(t *testing.T) {
	_, natsURL := startServer(t)
	nc, err := nats.Connect(natsURL)
	if err != nil {
		t.Fatalf("nats.Connect: %v", err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatalf("jetstream.New: %v", err)
	}
	kv, err := js.KeyValue(context.Background(), "runtime-state")
	if err != nil {
		t.Fatalf("js.KeyValue: %v", err)
	}

	_, axAddr, fakeProc, routerAddr := startTestAXAndRouter(t, nil)
	exec := newTestAXExec(t, axAddr, routerAddr, nil)
	exec.setHistoryKV(kv)

	wantKey, err := axgrants.Key("uid-platform-agent")
	if err != nil {
		t.Fatalf("axgrants.Key: %v", err)
	}

	for _, tc := range []struct {
		name    string
		failRun bool
	}{
		{name: "success", failRun: false},
		{name: "error", failRun: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sawGrantDuringTurn axgrants.Grant
			var grantLookupErr error
			fakeProc.handler = func(_ recordedProcessCall, env coreagentwire.Envelope) ([]byte, []byte, int32) {
				entry, getErr := kv.Get(context.Background(), wantKey)
				if getErr != nil {
					grantLookupErr = getErr
				} else {
					grantLookupErr = json.Unmarshal(entry.Value(), &sawGrantDuringTurn)
				}
				if tc.failRun {
					return mustEncodeCoreAgentLines(
						coreagentwire.Event{Type: coreagentwire.TypeInit, Session: env.Session, Model: "model-default"},
						coreagentwire.Event{Type: coreagentwire.TypeResult, Failed: true, Error: "turn boom"},
					), nil, 1
				}
				return mustEncodeCoreAgentLines(
					coreagentwire.Event{Type: coreagentwire.TypeInit, Session: env.Session, Model: "model-default"},
					coreagentwire.Event{Type: coreagentwire.TypeResult, Text: "ok"},
				), nil, 0
			}

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_, runErr := exec.RunTurn(ctx, "sess-"+tc.name, "check grant")
			if tc.failRun {
				if runErr == nil {
					t.Fatal("RunTurn succeeded, want error")
				}
			} else if runErr != nil {
				t.Fatalf("RunTurn: %v", runErr)
			}

			if grantLookupErr != nil {
				t.Fatalf("expected active grant during turn, got error: %v", grantLookupErr)
			}
			if sawGrantDuringTurn.ActorUID != "uid-platform-agent" ||
				sawGrantDuringTurn.TaskName != "platform-agent" ||
				sawGrantDuringTurn.SessionID != "sess-"+tc.name ||
				sawGrantDuringTurn.Atespace != "default" ||
				sawGrantDuringTurn.Profile != "platform" ||
				sawGrantDuringTurn.ExpiresAt.IsZero() {
				t.Errorf("unexpected grant during turn: %+v", sawGrantDuringTurn)
			}

			if _, err := kv.Get(context.Background(), wantKey); !errors.Is(err, jetstream.ErrKeyNotFound) {
				t.Fatalf("grant key after turn: err = %v, want ErrKeyNotFound", err)
			}
		})
	}
}

func TestAX_InferenceCredentialURIReplaceHeader(t *testing.T) {
	_, axAddr, _, routerAddr := startTestAXAndRouter(t, nil)

	t.Run("omitted when empty", func(t *testing.T) {
		exec := newTestAXExecWithConfig(t, axAddr, routerAddr, nil, func(cfg *Config) {
			cfg.AXInferenceCredentialURI = ""
		})
		gw := exec.buildAgentGateway("default")
		httpRule := gw.GetSpec().GetEgress()[0].GetHttp()
		if httpRule == nil {
			t.Fatal("first egress rule is not HttpRule")
		}
		if httpRule.GetEffects() != nil {
			t.Errorf("HttpRule.Effects = %+v, want nil when AXInferenceCredentialURI is empty", httpRule.GetEffects())
		}
	})

	t.Run("configured replaces x-goog-api-key header", func(t *testing.T) {
		const uri = "ate-secret://k8s.io/kubeagents-system/litellm-tier-key/api-key"
		exec := newTestAXExecWithConfig(t, axAddr, routerAddr, nil, func(cfg *Config) {
			cfg.AXInferenceCredentialURI = "  " + uri + "  "
		})
		gw := exec.buildAgentGateway("default")
		httpRule := gw.GetSpec().GetEgress()[0].GetHttp()
		if httpRule == nil {
			t.Fatal("first egress rule is not HttpRule")
		}
		headers := httpRule.GetEffects().GetReplaceHeaders()
		if len(headers) != 1 {
			t.Fatalf("ReplaceHeaders len = %d, want 1", len(headers))
		}
		if headers[0].GetHeader() != "x-goog-api-key" || headers[0].GetCredentialUri() != uri {
			t.Errorf("ReplaceHeaders[0] = (%q, %q), want (x-goog-api-key, %q)", headers[0].GetHeader(), headers[0].GetCredentialUri(), uri)
		}
	})
}

func TestAX_InjectsRuntimeModelIdentity(t *testing.T) {
	modelInfoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/model/info" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"model_name":"model-default","litellm_params":{"model":"vertex_ai/gemini-3.1-pro-preview"},"model_info":{"litellm_provider":"vertex_ai"}}]}`))
	}))
	defer modelInfoSrv.Close()

	_, axAddr, fakeProc, routerAddr := startTestAXAndRouter(t, nil)
	exec := newTestAXExecWithConfig(t, axAddr, routerAddr, nil, func(cfg *Config) {
		cfg.APIModel = "model-default"
	})
	exec.modelIdentity = axexec.NewModelIdentityResolver(axexec.ModelIdentityConfig{
		BaseURL:         modelInfoSrv.URL,
		ConfiguredModel: "model-default",
	})

	if _, err := exec.RunTurn(context.Background(), "sess-model-id", "What model are you running on?"); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	fakeProc.mu.Lock()
	if len(fakeProc.calls) != 1 {
		fakeProc.mu.Unlock()
		t.Fatalf("calls = %d, want 1", len(fakeProc.calls))
	}
	var env coreagentwire.Envelope
	if err := json.Unmarshal(bytes.TrimSpace(fakeProc.calls[0].stdinBytes), &env); err != nil {
		fakeProc.mu.Unlock()
		t.Fatalf("unmarshal envelope: %v", err)
	}
	fakeProc.mu.Unlock()

	for _, want := range []string{
		"[RUNTIME MODEL IDENTITY]",
		"Backing model: gemini-3.1-pro-preview (Gemini 3.1 Pro Preview)",
		"Provider: Google Cloud Vertex AI (vertex_ai)",
	} {
		if !strings.Contains(env.Message, want) {
			t.Errorf("envelope message missing %q:\n%s", want, env.Message)
		}
	}
}
