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
	"context"
	"fmt"
	"sync"
	"time"
)

// MockCollector synthesizes a realistic 251-agent AX fleet with live burst
// wake/suspend transitions for offline demos and automated tests.
type MockCollector struct {
	mu       sync.Mutex
	tick     int
	cluster  string
	atespace string
	lastSnap Snapshot
}

// NewMockCollector returns a deterministic mock collector.
func NewMockCollector(cluster, atespace string) *MockCollector {
	if cluster == "" {
		cluster = "kage-adc (mock)"
	}
	if atespace == "" {
		atespace = "default"
	}
	return &MockCollector{
		cluster:  cluster,
		atespace: atespace,
	}
}

// Collect generates the next mock snapshot frame with animated worker packing.
func (m *MockCollector) Collect(_ context.Context) (Snapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := time.Now().UTC()
	tick := m.tick
	m.tick++

	workers := []WorkerCard{
		{
			Name:          "gvisor-pool-6b9b57ffd8-7slrb",
			UID:           "ec075a15-39ce-4d43-a5fe-c75a586fb22b",
			NodeName:      "gke-kage-management-gvisor-pool-785063cd-1zem",
			Phase:         "Running",
			Ready:         true,
			CPUMillicores: 38,
			MemoryMiB:     142,
		},
		{
			Name:          "gvisor-pool-6b9b57ffd8-brthl",
			UID:           "05a93867-ca21-46d7-aca9-657435f1a727",
			NodeName:      "gke-kage-management-gvisor-pool-785063cd-1zem",
			Phase:         "Running",
			Ready:         true,
			CPUMillicores: 24,
			MemoryMiB:     98,
		},
		{
			Name:          "gvisor-pool-6b9b57ffd8-pbr65",
			UID:           "10504eb7-172d-4084-a250-ae922e4f177e",
			NodeName:      "gke-kage-management-gvisor-pool-785063cd-1zem",
			Phase:         "Running",
			Ready:         true,
			CPUMillicores: 19,
			MemoryMiB:     84,
		},
	}

	// Deterministic rotating burst of active agents across the 251-agent fleet.
	burstStart := (tick * 3) % 240
	runningSet := map[int]int{}
	startingSet := map[int]bool{}
	suspendingSet := map[int]bool{}
	for k := 0; k < 5; k++ {
		idx := ((burstStart + k*17) % 249) + 1
		runningSet[idx] = k % len(workers)
	}
	startingSet[((burstStart+91)%249)+1] = true
	suspendingSet[((burstStart+230)%249)+1] = true

	gwHash := "7a4f9c2e1b8d"
	tasks := make([]TaskItem, 0, 251)

	// 1. Platform agent (shared)
	platformRunning := tick%3 != 2
	platformItem := TaskItem{
		Name:          "platform-agent",
		Atespace:      m.atespace,
		State:         "Suspended",
		Actor:         "platform-agent",
		ActorUID:      "82d331b7-cc82-4836-89a2-2fbdbf08140e",
		Age:           "1d",
		Mode:          "shared",
		Gateway:       "kube-agents-agent-gw",
		GatewayHash:   gwHash,
		LastWakeAt:    now.Add(-45 * time.Second).Format(time.RFC3339),
		LastSuspendAt: now.Add(-12 * time.Second).Format(time.RFC3339),
	}
	if platformRunning {
		platformItem.State = "Running"
		platformItem.WorkerPod = workers[0].Name
		platformItem.LastWakeAt = now.Add(-18 * time.Second).Format(time.RFC3339)
		workers[0].ActiveActors = append(workers[0].ActiveActors, ActorPlacement{
			TaskName:  platformItem.Name,
			ActorUID:  platformItem.ActorUID,
			State:     platformItem.State,
			Mode:      platformItem.Mode,
			StartedAt: platformItem.LastWakeAt,
		})
	}
	tasks = append(tasks, platformItem)

	// 2. Interactive session agent
	sessionItem := TaskItem{
		Name:        "session-s-7e8650bc907c",
		Atespace:    m.atespace,
		State:       "Running",
		Actor:       "session-s-7e8650bc907c",
		ActorUID:    "0007eb59-febb-4895-b4d1-6942040365eb",
		Age:         "2h",
		Mode:        "session",
		WorkerPod:   workers[1].Name,
		Gateway:     "kube-agents-agent-gw",
		GatewayHash: gwHash,
		LastWakeAt:  now.Add(-2 * time.Minute).Format(time.RFC3339),
	}
	workers[1].ActiveActors = append(workers[1].ActiveActors, ActorPlacement{
		TaskName:  sessionItem.Name,
		ActorUID:  sessionItem.ActorUID,
		State:     sessionItem.State,
		Mode:      sessionItem.Mode,
		StartedAt: sessionItem.LastWakeAt,
	})
	tasks = append(tasks, sessionItem)

	// 3. 249 Cluster agents (total 251 tasks)
	for i := 1; i <= 249; i++ {
		name := fmt.Sprintf("cluster-agent-%03d", i)
		uid := fmt.Sprintf("c1a00000-0000-4000-8000-%012d", i)
		item := TaskItem{
			Name:          name,
			Atespace:      m.atespace,
			State:         "Suspended",
			Actor:         name,
			ActorUID:      uid,
			Age:           "15d",
			Mode:          "ephemeral",
			Gateway:       "kube-agents-agent-gw",
			GatewayHash:   gwHash,
			LastSuspendAt: now.Add(-time.Duration(10+i) * time.Minute).Format(time.RFC3339),
		}
		if workerIdx, ok := runningSet[i]; ok {
			item.State = "Running"
			item.WorkerPod = workers[workerIdx].Name
			item.LastWakeAt = now.Add(-time.Duration(2+workerIdx*3) * time.Second).Format(time.RFC3339)
			workers[workerIdx].ActiveActors = append(workers[workerIdx].ActiveActors, ActorPlacement{
				TaskName:  item.Name,
				ActorUID:  item.ActorUID,
				State:     item.State,
				Mode:      item.Mode,
				StartedAt: item.LastWakeAt,
			})
			workers[workerIdx].CPUMillicores += 45
			workers[workerIdx].MemoryMiB += 86
		} else if startingSet[i] {
			item.State = "Starting"
			item.WorkerPod = workers[2].Name
			item.LastWakeAt = now.Format(time.RFC3339)
		} else if suspendingSet[i] {
			item.State = "Suspending"
			item.LastSuspendAt = now.Format(time.RFC3339)
		}
		tasks = append(tasks, item)
	}

	sortTasks(tasks)

	var summary FleetSummary
	summary.Total = len(tasks)
	for _, t := range tasks {
		switch t.State {
		case "Running":
			summary.Running++
		case "Suspended":
			summary.Suspended++
		case "Starting", "Suspending":
			summary.Transitioning++
		case "Failed":
			summary.Failed++
		case "Drifted":
			summary.Drifted++
		}
	}

	var workersCPU, workersMem int64
	activeActors := 0
	for _, w := range workers {
		workersCPU += w.CPUMillicores
		workersMem += w.MemoryMiB
		activeActors += len(w.ActiveActors)
	}

	// Equivalent always-on pods: 500m CPU and 1024 MiB RAM per registered agent.
	equivCPU := int64(summary.Total) * 500
	equivMem := int64(summary.Total) * 1024
	consolidation := computeConsolidation(workersMem, equivMem)

	events := []ProxyEvent{
		{
			Timestamp:     now.Add(-1 * time.Second).Format(time.RFC3339),
			Source:        "kube-proxy",
			Decision:      "ALLOWED",
			StatusCode:    200,
			Method:        "GET",
			Resource:      "/api/v1/nodes",
			Actor:         "actor/default/session-s-7e8650bc907c",
			ActorUID:      "0007eb59-febb-4895-b4d1-6942040365eb",
			Authenticator: "jwt",
			Reason:        "active-turn-grant",
			DurationMs:    14.2,
		},
		{
			Timestamp:     now.Add(-3 * time.Second).Format(time.RFC3339),
			Source:        "kube-proxy",
			Decision:      "REFUSED",
			StatusCode:    403,
			Method:        "GET",
			Resource:      "/api/v1/nodes",
			Actor:         "actor/default/platform-agent",
			ActorUID:      "82d331b7-cc82-4836-89a2-2fbdbf08140e",
			Authenticator: "jwt",
			Reason:        "caller.ax-task-grant (post-turn expired)",
			DurationMs:    0.52,
		},
		{
			Timestamp:     now.Add(-6 * time.Second).Format(time.RFC3339),
			Source:        "kube-proxy",
			Decision:      "REDACTED",
			StatusCode:    403,
			Method:        "GET",
			Resource:      "/api/v1/namespaces/kubeagents-system/secrets",
			Actor:         fmt.Sprintf("actor/default/cluster-agent-%03d", ((burstStart)%249)+1),
			ActorUID:      fmt.Sprintf("c1a00000-0000-4000-8000-%012d", ((burstStart)%249)+1),
			Authenticator: "jwt",
			Reason:        "policy.secret-read-blocked",
			DurationMs:    0.41,
		},
		{
			Timestamp:     now.Add(-9 * time.Second).Format(time.RFC3339),
			Source:        "kube-proxy",
			Decision:      "REFUSED",
			StatusCode:    403,
			Method:        "GET",
			Resource:      "/api/v1/namespaces/kubeagents-system/pods/platform-agent-a2a-gateway/log",
			Actor:         "actor/default/cluster-agent-042",
			ActorUID:      "c1a00000-0000-4000-8000-000000000042",
			Authenticator: "jwt",
			Reason:        "caller.profile-log-read",
			DurationMs:    0.58,
		},
		{
			Timestamp:     now.Add(-12 * time.Second).Format(time.RFC3339),
			Source:        "credential-proxy",
			Decision:      "ALLOWED",
			StatusCode:    200,
			Method:        "POST",
			Resource:      "/v1/inference/chat/completions",
			Actor:         "actor/default/platform-agent",
			Authenticator: "oidc-broker",
			Reason:        "credential-injected-out-of-sandbox",
			DurationMs:    18.6,
		},
		{
			Timestamp:     now.Add(-16 * time.Second).Format(time.RFC3339),
			Source:        "kube-proxy",
			Decision:      "ALLOWED",
			StatusCode:    200,
			Method:        "GET",
			Resource:      "/apis/apps/v1/namespaces/default/deployments",
			Actor:         fmt.Sprintf("actor/default/cluster-agent-%03d", ((burstStart+17)%249)+1),
			ActorUID:      fmt.Sprintf("c1a00000-0000-4000-8000-%012d", ((burstStart+17)%249)+1),
			Authenticator: "jwt",
			Reason:        "active-turn-grant",
			DurationMs:    9.4,
		},
	}

	snap := Snapshot{
		GeneratedAt: now.Format(time.RFC3339),
		Mode:        "mock",
		Cluster:     m.cluster,
		Atespace:    m.atespace,
		Fleet:       summary,
		WorkerPool: WorkerPoolSummary{
			PoolName:                 "gvisor-pool",
			ReadyWorkers:             3,
			TotalWorkers:             3,
			ActiveActors:             activeActors,
			NodeName:                 "gke-kage-management-gvisor-pool-785063cd-1zem",
			NodeCPUMillicores:        340 + int64((tick%5)*25),
			NodeCPUPercent:           9 + (tick % 4),
			NodeMemoryMiB:            3620 + int64((tick%5)*40),
			NodeMemoryPercent:        27,
			WorkersCPUMillicores:     workersCPU,
			WorkersMemoryMiB:         workersMem,
			EquivalentAlwaysOnCPUMc:  equivCPU,
			EquivalentAlwaysOnMemMiB: equivMem,
			ConsolidationPercent:     consolidation,
			Workers:                  workers,
		},
		Security: SecuritySummary{
			SandboxCredentialsCount: 0,
			SnapshotSecretsCount:    0,
			PolicyFixturePassed:     205,
			PolicyFixtureTotal:      205,
			OIDCActorJWTPercent:     100,
			AllowedCount:            3,
			RefusedCount:            2,
			RedactedCount:           1,
			GatewayName:             "kube-agents-agent-gw",
			GatewayHash:             gwHash,
		},
		Drift: DriftStatus{
			Drifted:            false,
			Reason:             "GatewaySynced",
			Message:            "All AX tasks match gateway revision " + gwHash,
			LastTransitionTime: now.Add(-15 * time.Minute).Format(time.RFC3339),
		},
		Tasks:       tasks,
		ProxyEvents: events,
	}

	m.lastSnap = snap
	return snap, nil
}

// DescribeTask returns mock detail metadata for any task in the latest snapshot.
func (m *MockCollector) DescribeTask(_ context.Context, name string) (TaskDetail, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	for _, t := range m.lastSnap.Tasks {
		if t.Name == name {
			readyStatus := "False"
			readyReason := "Suspended"
			readyMsg := "Actor is suspended (0 CPU, GCS snapshot at rest)"
			if t.State == "Running" {
				readyStatus = "True"
				readyReason = "Running"
				readyMsg = "Actor is active in gVisor sandbox on " + t.WorkerPod
			}
			return TaskDetail{
				TaskItem:  t,
				UID:       t.ActorUID,
				Template:  "default/ax-43385a78915a3840",
				SessionID: t.ActorUID,
				Image:     "us-central1-docker.pkg.dev/agentic-harness-demo/ate-images/ax-kube-agent:latest",
				Resources: "cpu=500m memory=1Gi",
				Conditions: []TaskCondition{
					{
						Type:    "WorkspaceReady",
						Status:  "True",
						Reason:  "SetupComplete",
						Message: "Workspace requires no setup",
					},
					{
						Type:    "Ready",
						Status:  readyStatus,
						Reason:  readyReason,
						Message: readyMsg,
					},
				},
			}, nil
		}
	}
	return TaskDetail{}, fmt.Errorf("task %q not found", name)
}

func computeConsolidation(actualMiB, equivalentMiB int64) float64 {
	if equivalentMiB <= 0 {
		return 0
	}
	saved := float64(equivalentMiB-actualMiB) / float64(equivalentMiB) * 100
	if saved < 0 {
		return 0
	}
	if saved > 99.9 {
		return 99.9
	}
	return float64(int(saved*10)) / 10
}
