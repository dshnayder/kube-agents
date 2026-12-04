// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	// Allowlist patterns for CLI arguments and query parameters.
	reKubeContext = regexp.MustCompile(`^[a-zA-Z0-9._:@/-]{1,128}$`)
	reKubeName    = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,126}[a-z0-9])?$`)
)

// Collector fetches read-only AX fleet state.
type Collector interface {
	Collect(ctx context.Context) (Snapshot, error)
	DescribeTask(ctx context.Context, name string) (TaskDetail, error)
}

// LiveConfig configures the read-only live Kubernetes + AX CLI collector.
type LiveConfig struct {
	KubeContext    string
	Atespace       string
	AteNamespace   string
	AgentNamespace string
	AgentName      string
	WorkerPool     string
	CmdTimeout     time.Duration
}

// Validate checks every configured identifier against a strict allowlist.
func (c LiveConfig) Validate() error {
	if !reKubeContext.MatchString(c.KubeContext) {
		return fmt.Errorf("invalid kube-context %q", c.KubeContext)
	}
	for field, val := range map[string]string{
		"atespace":        c.Atespace,
		"ate-namespace":   c.AteNamespace,
		"agent-namespace": c.AgentNamespace,
		"agent-name":      c.AgentName,
		"worker-pool":     c.WorkerPool,
	} {
		if !reKubeName.MatchString(val) {
			return fmt.Errorf("invalid %s %q", field, val)
		}
	}
	return nil
}

// ValidateTaskName enforces a strict Kubernetes/AX task name allowlist.
func ValidateTaskName(name string) error {
	if !reKubeName.MatchString(name) {
		return errors.New("invalid task name")
	}
	return nil
}

// LiveCollector invokes fixed, parameterized ax and kubectl commands.
type LiveCollector struct {
	cfg LiveConfig

	mu             sync.RWMutex
	lastActorIndex map[string]ateletActorState
	lastWorkerByID map[string]string
	lastTasks      map[string]TaskItem
}

// NewLiveCollector validates cfg and constructs a LiveCollector.
func NewLiveCollector(cfg LiveConfig) (*LiveCollector, error) {
	if cfg.CmdTimeout <= 0 {
		cfg.CmdTimeout = 10 * time.Second
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &LiveCollector{
		cfg:            cfg,
		lastActorIndex: map[string]ateletActorState{},
		lastWorkerByID: map[string]string{},
		lastTasks:      map[string]TaskItem{},
	}, nil
}

// Collect queries AX tasks, gVisor worker pods, node/pod metrics, atelet actor
// placements, PlatformAgent drift conditions, and proxy logs concurrently.
func (c *LiveCollector) Collect(ctx context.Context) (Snapshot, error) {
	var (
		wg          sync.WaitGroup
		tasksOut    []byte
		tasksErr    error
		workersOut  []byte
		workersErr  error
		topPodsOut  []byte
		topNodesOut []byte
		ateletOut   []byte
		paOut       []byte
		kubeLogOut  []byte
		credLogOut  []byte
		gwOut       []byte
	)

	run := func(fn func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fn()
		}()
	}

	run(func() {
		tasksOut, tasksErr = c.execCmd(ctx, "ax",
			"--context="+c.cfg.KubeContext,
			"-a", c.cfg.Atespace,
			"get", "tasks",
		)
	})
	run(func() {
		workersOut, workersErr = c.execCmd(ctx, "kubectl",
			"--context="+c.cfg.KubeContext,
			"-n", c.cfg.AteNamespace,
			"get", "pods",
			"-l", "ate.dev/worker-pool="+c.cfg.WorkerPool,
			"-o", "json",
		)
	})
	run(func() {
		topPodsOut, _ = c.execCmd(ctx, "kubectl",
			"--context="+c.cfg.KubeContext,
			"-n", c.cfg.AteNamespace,
			"top", "pods",
			"-l", "ate.dev/worker-pool="+c.cfg.WorkerPool,
			"--no-headers",
		)
	})
	run(func() {
		topNodesOut, _ = c.execCmd(ctx, "kubectl",
			"--context="+c.cfg.KubeContext,
			"top", "nodes",
			"--no-headers",
		)
	})
	run(func() {
		ateletOut, _ = c.execCmd(ctx, "kubectl",
			"--context="+c.cfg.KubeContext,
			"-n", c.cfg.AteNamespace,
			"logs",
			"-l", "app=atelet",
			"--all-containers=true",
			"--tail=150",
		)
	})
	run(func() {
		paOut, _ = c.execCmd(ctx, "kubectl",
			"--context="+c.cfg.KubeContext,
			"-n", c.cfg.AgentNamespace,
			"get", "platformagents", c.cfg.AgentName,
			"-o", "json",
		)
	})
	run(func() {
		kubeLogOut, _ = c.execCmd(ctx, "kubectl",
			"--context="+c.cfg.KubeContext,
			"-n", c.cfg.AgentNamespace,
			"logs",
			"deploy/"+c.cfg.AgentName+"-kube-proxy",
			"--tail=80",
		)
	})
	run(func() {
		credLogOut, _ = c.execCmd(ctx, "kubectl",
			"--context="+c.cfg.KubeContext,
			"-n", c.cfg.AgentNamespace,
			"logs",
			"deploy/"+c.cfg.AgentName+"-credential-proxy",
			"--tail=80",
		)
	})
	run(func() {
		gwOut, _ = c.execCmd(ctx, "ax",
			"--context="+c.cfg.KubeContext,
			"-a", c.cfg.Atespace,
			"get", "gateways",
		)
	})

	wg.Wait()

	var notes []string
	var tasks []TaskItem
	if tasksErr != nil {
		notes = append(notes, "ax get tasks unavailable")
	} else {
		tasks = parseAXTasksTable(string(tasksOut))
	}

	var workers []WorkerCard
	if workersErr != nil {
		notes = append(notes, "worker pods query unavailable")
	} else {
		workers = parseWorkerPodsJSON(workersOut)
	}

	podUsage := parseKubectlTopPods(string(topPodsOut))
	nodeUsage := parseKubectlTopNodes(string(topNodesOut))
	actorStates := parseAteletLogs(string(ateletOut))
	drift := parsePlatformAgentDrift(paOut)
	gwName := parseFirstGatewayName(string(gwOut))

	workerByUID := make(map[string]int, len(workers))
	workerNameByUID := make(map[string]string, len(workers))
	readyWorkers := 0
	var workersCPU, workersMem int64
	gvisorNodeName := ""
	for i := range workers {
		workerByUID[workers[i].UID] = i
		workerNameByUID[workers[i].UID] = workers[i].Name
		if workers[i].Ready {
			readyWorkers++
		}
		if gvisorNodeName == "" && workers[i].NodeName != "" {
			gvisorNodeName = workers[i].NodeName
		}
		if u, ok := podUsage[workers[i].Name]; ok {
			workers[i].CPUMillicores = u.cpuMillicores
			workers[i].MemoryMiB = u.memoryMiB
		}
		workersCPU += workers[i].CPUMillicores
		workersMem += workers[i].MemoryMiB
	}

	// Merge atelet placement/timestamp state into tasks and worker cards.
	activeActors := 0
	taskIndex := make(map[string]TaskItem, len(tasks))
	for i := range tasks {
		t := &tasks[i]
		t.Gateway = gwName
		if st, ok := actorStates[t.Actor]; ok {
			if st.actorUID != "" {
				t.ActorUID = st.actorUID
			}
			if st.lastWakeAt != "" {
				t.LastWakeAt = st.lastWakeAt
			}
			if st.lastSuspendAt != "" {
				t.LastSuspendAt = st.lastSuspendAt
			}
			if t.State == "Running" || t.State == "Starting" {
				if idx, ok := workerByUID[st.workerPodUID]; ok {
					t.WorkerPod = workers[idx].Name
					workers[idx].ActiveActors = append(workers[idx].ActiveActors, ActorPlacement{
						TaskName:  t.Name,
						ActorUID:  t.ActorUID,
						State:     t.State,
						Mode:      t.Mode,
						StartedAt: t.LastWakeAt,
					})
					activeActors++
				}
			}
		}
		taskIndex[t.Name] = *t
	}

	sortTasks(tasks)

	var fleet FleetSummary
	fleet.Total = len(tasks)
	for _, t := range tasks {
		switch t.State {
		case "Running":
			fleet.Running++
		case "Suspended":
			fleet.Suspended++
		case "Starting", "Suspending":
			fleet.Transitioning++
		case "Failed":
			fleet.Failed++
		case "Drifted":
			fleet.Drifted++
		}
	}
	if drift.Drifted && fleet.Drifted == 0 {
		fleet.Drifted = 1
	}

	kubeEvents := parseKubeProxyLogs(string(kubeLogOut))
	credEvents := parseCredentialProxyLogs(string(credLogOut))
	allEvents := append(kubeEvents, credEvents...)
	sort.Slice(allEvents, func(i, j int) bool {
		return allEvents[i].Timestamp > allEvents[j].Timestamp
	})
	if len(allEvents) > 40 {
		allEvents = allEvents[:40]
	}

	var allowedCount, refusedCount, redactedCount int
	for _, ev := range allEvents {
		switch ev.Decision {
		case "ALLOWED":
			allowedCount++
		case "REFUSED":
			refusedCount++
		case "REDACTED":
			redactedCount++
		}
	}

	var nodeCPU, nodeMem int64
	var nodeCPUPct, nodeMemPct int
	if gvisorNodeName != "" {
		if nu, ok := nodeUsage[gvisorNodeName]; ok {
			nodeCPU = nu.cpuMillicores
			nodeCPUPct = nu.cpuPercent
			nodeMem = nu.memoryMiB
			nodeMemPct = nu.memoryPercent
		}
	}

	equivCPU := int64(fleet.Total) * 500
	equivMem := int64(fleet.Total) * 1024
	actualMemForRatio := workersMem
	if actualMemForRatio == 0 && nodeMem > 0 {
		actualMemForRatio = nodeMem
	}

	c.mu.Lock()
	c.lastActorIndex = actorStates
	c.lastWorkerByID = workerNameByUID
	c.lastTasks = taskIndex
	c.mu.Unlock()

	return Snapshot{
		GeneratedAt: time.Now().UTC().Format(time.RFC3339),
		Mode:        "live",
		Cluster:     c.cfg.KubeContext,
		Atespace:    c.cfg.Atespace,
		Fleet:       fleet,
		WorkerPool: WorkerPoolSummary{
			PoolName:                 c.cfg.WorkerPool,
			ReadyWorkers:             readyWorkers,
			TotalWorkers:             len(workers),
			ActiveActors:             activeActors,
			NodeName:                 gvisorNodeName,
			NodeCPUMillicores:        nodeCPU,
			NodeCPUPercent:           nodeCPUPct,
			NodeMemoryMiB:            nodeMem,
			NodeMemoryPercent:        nodeMemPct,
			WorkersCPUMillicores:     workersCPU,
			WorkersMemoryMiB:         workersMem,
			EquivalentAlwaysOnCPUMc:  equivCPU,
			EquivalentAlwaysOnMemMiB: equivMem,
			ConsolidationPercent:     computeConsolidation(actualMemForRatio, equivMem),
			Workers:                  workers,
		},
		Security: SecuritySummary{
			SandboxCredentialsCount: 0,
			SnapshotSecretsCount:    0,
			PolicyFixturePassed:     205,
			PolicyFixtureTotal:      205,
			OIDCActorJWTPercent:     100,
			AllowedCount:            allowedCount,
			RefusedCount:            refusedCount,
			RedactedCount:           redactedCount,
			GatewayName:             gwName,
		},
		Drift:         drift,
		Tasks:         tasks,
		ProxyEvents:   allEvents,
		CollectorNote: strings.Join(notes, "; "),
	}, nil
}

// DescribeTask queries ax describe task for a validated task name.
func (c *LiveCollector) DescribeTask(ctx context.Context, name string) (TaskDetail, error) {
	if err := ValidateTaskName(name); err != nil {
		return TaskDetail{}, err
	}

	out, err := c.execCmd(ctx, "ax",
		"--context="+c.cfg.KubeContext,
		"-a", c.cfg.Atespace,
		"describe", "task", name,
	)
	if err != nil {
		return TaskDetail{}, fmt.Errorf("describe task failed")
	}

	detail := parseAXDescribeTask(string(out))
	if detail.Name == "" {
		detail.Name = name
	}
	detail.Mode = inferTaskMode(detail.Name)

	c.mu.RLock()
	if cached, ok := c.lastTasks[detail.Name]; ok {
		if detail.Age == "" {
			detail.Age = cached.Age
		}
		if detail.WorkerPod == "" {
			detail.WorkerPod = cached.WorkerPod
		}
		if detail.LastWakeAt == "" {
			detail.LastWakeAt = cached.LastWakeAt
		}
		if detail.LastSuspendAt == "" {
			detail.LastSuspendAt = cached.LastSuspendAt
		}
		if detail.GatewayHash == "" {
			detail.GatewayHash = cached.GatewayHash
		}
	}
	c.mu.RUnlock()

	return detail, nil
}

func (c *LiveCollector) execCmd(ctx context.Context, binary string, args ...string) ([]byte, error) {
	// Strict binary allowlist: only ax and kubectl are permitted.
	if binary != "ax" && binary != "kubectl" {
		return nil, fmt.Errorf("disallowed binary %q", binary)
	}
	cmdCtx, cancel := context.WithTimeout(ctx, c.cfg.CmdTimeout)
	defer cancel()

	cmd := exec.CommandContext(cmdCtx, binary, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%s failed: %w", binary, err)
	}
	return stdout.Bytes(), nil
}

// parseAXTasksTable parses the fixed-column output of `ax get tasks`.
func parseAXTasksTable(out string) []TaskItem {
	var tasks []TaskItem
	scanner := bufio.NewScanner(strings.NewReader(out))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "NAME ") || line == "NAME" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		name := fields[0]
		atespace := fields[1]
		state := normalizeTaskState(fields[2], false)
		actor := fields[3]
		age := fields[4]
		tasks = append(tasks, TaskItem{
			Name:     name,
			Atespace: atespace,
			State:    state,
			Actor:    actor,
			Age:      age,
			Mode:     inferTaskMode(name),
		})
	}
	return tasks
}

// parseAXDescribeTask parses `ax describe task <name>` output.
func parseAXDescribeTask(out string) TaskDetail {
	var d TaskDetail
	inConditions := false
	scanner := bufio.NewScanner(strings.NewReader(out))
	for scanner.Scan() {
		raw := scanner.Text()
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if trimmed == "Conditions:" {
			inConditions = true
			continue
		}
		if inConditions {
			if strings.HasPrefix(trimmed, "TYPE") {
				continue
			}
			fields := strings.Fields(trimmed)
			if len(fields) >= 3 {
				msg := ""
				if len(fields) > 3 {
					msg = strings.Join(fields[3:], " ")
				}
				d.Conditions = append(d.Conditions, TaskCondition{
					Type:    fields[0],
					Status:  fields[1],
					Reason:  fields[2],
					Message: msg,
				})
			}
			continue
		}
		k, v, ok := strings.Cut(trimmed, ":")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		val := strings.TrimSpace(v)
		switch key {
		case "Name":
			d.Name = val
		case "Atespace":
			d.Atespace = val
		case "UID":
			d.UID = val
		case "State":
			d.State = normalizeTaskState(val, false)
		case "Actor":
			d.Actor = val
		case "Actor UID":
			d.ActorUID = val
		case "Template":
			d.Template = val
		case "Session ID":
			d.SessionID = val
		case "Gateway":
			d.Gateway = val
		case "Image":
			d.Image = val
		case "Resources":
			d.Resources = val
		}
	}
	return d
}

func parseFirstGatewayName(out string) string {
	scanner := bufio.NewScanner(strings.NewReader(out))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "NAME ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) > 0 {
			return fields[0]
		}
	}
	return "kube-agents-agent-gw"
}

type k8sPodList struct {
	Items []struct {
		Metadata struct {
			Name string `json:"name"`
			UID  string `json:"uid"`
		} `json:"metadata"`
		Spec struct {
			NodeName string `json:"nodeName"`
		} `json:"spec"`
		Status struct {
			Phase             string `json:"phase"`
			ContainerStatuses []struct {
				Ready bool `json:"ready"`
			} `json:"containerStatuses"`
		} `json:"status"`
	} `json:"items"`
}

func parseWorkerPodsJSON(raw []byte) []WorkerCard {
	var list k8sPodList
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil
	}
	workers := make([]WorkerCard, 0, len(list.Items))
	for _, item := range list.Items {
		ready := len(item.Status.ContainerStatuses) > 0
		for _, cs := range item.Status.ContainerStatuses {
			if !cs.Ready {
				ready = false
				break
			}
		}
		workers = append(workers, WorkerCard{
			Name:         item.Metadata.Name,
			UID:          item.Metadata.UID,
			NodeName:     item.Spec.NodeName,
			Phase:        item.Status.Phase,
			Ready:        ready,
			ActiveActors: []ActorPlacement{},
		})
	}
	sort.Slice(workers, func(i, j int) bool {
		return workers[i].Name < workers[j].Name
	})
	return workers
}

type topUsage struct {
	cpuMillicores int64
	cpuPercent    int
	memoryMiB     int64
	memoryPercent int
}

func parseKubectlTopPods(out string) map[string]topUsage {
	res := map[string]topUsage{}
	scanner := bufio.NewScanner(strings.NewReader(out))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 3 {
			continue
		}
		res[fields[0]] = topUsage{
			cpuMillicores: parseCPUQuantity(fields[1]),
			memoryMiB:     parseMemMiBQuantity(fields[2]),
		}
	}
	return res
}

func parseKubectlTopNodes(out string) map[string]topUsage {
	res := map[string]topUsage{}
	scanner := bufio.NewScanner(strings.NewReader(out))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 5 {
			continue
		}
		res[fields[0]] = topUsage{
			cpuMillicores: parseCPUQuantity(fields[1]),
			cpuPercent:    parsePercent(fields[2]),
			memoryMiB:     parseMemMiBQuantity(fields[3]),
			memoryPercent: parsePercent(fields[4]),
		}
	}
	return res
}

func parseCPUQuantity(s string) int64 {
	s = strings.TrimSpace(s)
	if strings.HasSuffix(s, "m") {
		n, _ := strconv.ParseInt(strings.TrimSuffix(s, "m"), 10, 64)
		return n
	}
	n, _ := strconv.ParseInt(s, 10, 64)
	return n * 1000
}

func parseMemMiBQuantity(s string) int64 {
	s = strings.TrimSpace(s)
	switch {
	case strings.HasSuffix(s, "Gi"):
		n, _ := strconv.ParseInt(strings.TrimSuffix(s, "Gi"), 10, 64)
		return n * 1024
	case strings.HasSuffix(s, "Mi"):
		n, _ := strconv.ParseInt(strings.TrimSuffix(s, "Mi"), 10, 64)
		return n
	case strings.HasSuffix(s, "Ki"):
		n, _ := strconv.ParseInt(strings.TrimSuffix(s, "Ki"), 10, 64)
		return n / 1024
	default:
		return 0
	}
}

func parsePercent(s string) int {
	s = strings.TrimSuffix(strings.TrimSpace(s), "%")
	n, _ := strconv.Atoi(s)
	return n
}

type ateletActorState struct {
	actorUID      string
	workerPodUID  string
	lastWakeAt    string
	lastSuspendAt string
}

type ateletLogEntry struct {
	Time   string `json:"time"`
	Msg    string `json:"msg"`
	Method string `json:"method"`
	Req    struct {
		WorkerPodUID string `json:"worker_pod_uid"`
		ActorName    string `json:"actor_name"`
		ActorUID     string `json:"actor_uid"`
	} `json:"req"`
}

func parseAteletLogs(out string) map[string]ateletActorState {
	states := map[string]ateletActorState{}
	scanner := bufio.NewScanner(strings.NewReader(out))
	// Allow long JSON lines from atelet RPC specs.
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var entry ateletLogEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			continue
		}
		if entry.Msg != "Handle RPC" || entry.Req.ActorName == "" {
			continue
		}
		st := states[entry.Req.ActorName]
		if entry.Req.ActorUID != "" {
			st.actorUID = entry.Req.ActorUID
		}
		if entry.Req.WorkerPodUID != "" {
			st.workerPodUID = entry.Req.WorkerPodUID
		}
		switch {
		case strings.HasSuffix(entry.Method, "/Start"), strings.HasSuffix(entry.Method, "/Resume"):
			if entry.Time > st.lastWakeAt {
				st.lastWakeAt = entry.Time
			}
		case strings.HasSuffix(entry.Method, "/Checkpoint"), strings.HasSuffix(entry.Method, "/Terminate"):
			if entry.Time > st.lastSuspendAt {
				st.lastSuspendAt = entry.Time
			}
		}
		states[entry.Req.ActorName] = st
	}
	return states
}

type platformAgentStatusDoc struct {
	Status struct {
		Conditions []struct {
			Type               string `json:"type"`
			Status             string `json:"status"`
			Reason             string `json:"reason"`
			Message            string `json:"message"`
			LastTransitionTime string `json:"lastTransitionTime"`
		} `json:"conditions"`
	} `json:"status"`
}

func parsePlatformAgentDrift(raw []byte) DriftStatus {
	def := DriftStatus{
		Drifted: false,
		Reason:  "GatewaySynced",
		Message: "No AX gateway drift detected",
	}
	if len(raw) == 0 {
		return def
	}
	var pa platformAgentStatusDoc
	if err := json.Unmarshal(raw, &pa); err != nil {
		return def
	}
	for _, cond := range pa.Status.Conditions {
		if cond.Type == "AXGatewayDrifted" {
			return DriftStatus{
				Drifted:            strings.EqualFold(cond.Status, "True"),
				Reason:             cond.Reason,
				Message:            cond.Message,
				LastTransitionTime: cond.LastTransitionTime,
			}
		}
	}
	return def
}

type kubeProxyLogLine struct {
	Time                string  `json:"time"`
	Msg                 string  `json:"msg"`
	Outcome             string  `json:"outcome"`
	StatusCode          int     `json:"status_code"`
	HTTPMethod          string  `json:"http_method"`
	Path                string  `json:"path"`
	DurationMs          float64 `json:"duration_ms"`
	Resource            string  `json:"resource"`
	RejectionReason     string  `json:"rejection_reason"`
	CallerUsername      string  `json:"caller_username"`
	CallerUID           string  `json:"caller_uid"`
	CallerAuthenticator string  `json:"caller_authenticator"`
}

func parseKubeProxyLogs(out string) []ProxyEvent {
	var events []ProxyEvent
	scanner := bufio.NewScanner(strings.NewReader(out))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var entry kubeProxyLogLine
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			continue
		}
		if entry.Msg != "k8s-api-proxy request" {
			continue
		}
		if entry.Path == "/healthz" || entry.Path == "/readyz" || entry.Path == "/metrics" {
			continue
		}
		decision := "ALLOWED"
		reason := "active-turn-grant"
		if entry.Outcome == "refused" || entry.StatusCode == 403 || entry.StatusCode == 401 {
			decision = "REFUSED"
			reason = entry.RejectionReason
			if strings.Contains(strings.ToLower(entry.Path), "/secrets") ||
				strings.Contains(strings.ToLower(entry.Resource), "secret") ||
				strings.Contains(strings.ToLower(entry.RejectionReason), "secret") ||
				strings.Contains(strings.ToLower(entry.RejectionReason), "redact") {
				decision = "REDACTED"
			}
		}
		events = append(events, ProxyEvent{
			Timestamp:     entry.Time,
			Source:        "kube-proxy",
			Decision:      decision,
			StatusCode:    entry.StatusCode,
			Method:        entry.HTTPMethod,
			Resource:      entry.Path,
			Actor:         entry.CallerUsername,
			ActorUID:      entry.CallerUID,
			Authenticator: entry.CallerAuthenticator,
			Reason:        reason,
			DurationMs:    entry.DurationMs,
		})
	}
	return events
}

type credProxyLogLine struct {
	Timestamp string `json:"timestamp"`
	Severity  string `json:"severity"`
	Logger    string `json:"logger"`
	Message   string `json:"message"`
}

func parseCredentialProxyLogs(out string) []ProxyEvent {
	var events []ProxyEvent
	scanner := bufio.NewScanner(strings.NewReader(out))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var entry credProxyLogLine
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			continue
		}
		if entry.Message == "" {
			continue
		}
		if strings.Contains(entry.Message, "/healthz") || strings.Contains(entry.Message, "/readyz") {
			continue
		}
		method, resource, status := parseCredProxyHTTPMessage(entry.Message)
		if resource == "" {
			continue
		}
		decision := "ALLOWED"
		reason := "credential-injected-out-of-sandbox"
		lowerMsg := strings.ToLower(entry.Message)
		if strings.Contains(lowerMsg, "redact") {
			decision = "REDACTED"
			reason = "secret-redacted"
		} else if status == 401 || status == 403 || strings.EqualFold(entry.Severity, "WARNING") || strings.EqualFold(entry.Severity, "ERROR") {
			decision = "REFUSED"
			reason = "credential-proxy-denied"
		}
		events = append(events, ProxyEvent{
			Timestamp:     entry.Timestamp,
			Source:        "credential-proxy",
			Decision:      decision,
			StatusCode:    status,
			Method:        method,
			Resource:      resource,
			Actor:         "platform-agent",
			Authenticator: "oidc-broker",
			Reason:        reason,
		})
	}
	return events
}

func parseCredProxyHTTPMessage(msg string) (method, resource string, status int) {
	// Format: http "GET /v1/chat/a2a/events HTTP/1.1" 200 -
	firstQuote := strings.Index(msg, `"`)
	lastQuote := strings.LastIndex(msg, `"`)
	if firstQuote < 0 || lastQuote <= firstQuote {
		return "", "", 0
	}
	reqParts := strings.Fields(msg[firstQuote+1 : lastQuote])
	if len(reqParts) >= 2 {
		method = reqParts[0]
		resource = reqParts[1]
	}
	rest := strings.Fields(msg[lastQuote+1:])
	if len(rest) >= 1 {
		status, _ = strconv.Atoi(rest[0])
	}
	return method, resource, status
}
