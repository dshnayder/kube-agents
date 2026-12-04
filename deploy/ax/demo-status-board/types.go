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
	"sort"
	"strconv"
	"strings"
)

// Snapshot is the complete read-only state payload served by GET /api/snapshot
// and streamed over GET /api/events.
type Snapshot struct {
	GeneratedAt   string            `json:"generatedAt"`
	Mode          string            `json:"mode"` // "live" or "mock"
	Cluster       string            `json:"cluster"`
	Atespace      string            `json:"atespace"`
	Fleet         FleetSummary      `json:"fleet"`
	WorkerPool    WorkerPoolSummary `json:"workerPool"`
	Security      SecuritySummary   `json:"security"`
	Drift         DriftStatus       `json:"drift"`
	Tasks         []TaskItem        `json:"tasks"`
	ProxyEvents   []ProxyEvent      `json:"proxyEvents"`
	CollectorNote string            `json:"collectorNote,omitempty"`
}

// FleetSummary aggregates task counts across the registered AX fleet.
type FleetSummary struct {
	Total         int `json:"total"`
	Running       int `json:"running"`
	Suspended     int `json:"suspended"`
	Transitioning int `json:"transitioning"`
	Failed        int `json:"failed"`
	Drifted       int `json:"drifted"`
}

// WorkerPoolSummary summarizes shared gVisor worker pods and compute consolidation.
type WorkerPoolSummary struct {
	PoolName                 string       `json:"poolName"`
	ReadyWorkers             int          `json:"readyWorkers"`
	TotalWorkers             int          `json:"totalWorkers"`
	ActiveActors             int          `json:"activeActors"`
	NodeName                 string       `json:"nodeName"`
	NodeCPUMillicores        int64        `json:"nodeCpuMillicores"`
	NodeCPUPercent           int          `json:"nodeCpuPercent"`
	NodeMemoryMiB            int64        `json:"nodeMemoryMiB"`
	NodeMemoryPercent        int          `json:"nodeMemoryPercent"`
	WorkersCPUMillicores     int64        `json:"workersCpuMillicores"`
	WorkersMemoryMiB         int64        `json:"workersMemoryMiB"`
	EquivalentAlwaysOnCPUMc  int64        `json:"equivalentAlwaysOnCpuMillicores"`
	EquivalentAlwaysOnMemMiB int64        `json:"equivalentAlwaysOnMemoryMiB"`
	ConsolidationPercent     float64      `json:"consolidationPercent"`
	Workers                  []WorkerCard `json:"workers"`
}

// WorkerCard describes a single shared gVisor worker pod and its live packed actors.
type WorkerCard struct {
	Name          string           `json:"name"`
	UID           string           `json:"uid"`
	NodeName      string           `json:"nodeName"`
	Phase         string           `json:"phase"`
	Ready         bool             `json:"ready"`
	CPUMillicores int64            `json:"cpuMillicores"`
	MemoryMiB     int64            `json:"memoryMiB"`
	ActiveActors  []ActorPlacement `json:"activeActors"`
}

// ActorPlacement represents a live actor executing on a worker pod.
type ActorPlacement struct {
	TaskName  string `json:"taskName"`
	ActorUID  string `json:"actorUid"`
	State     string `json:"state"`
	Mode      string `json:"mode"`
	StartedAt string `json:"startedAt,omitempty"`
}

// SecuritySummary reports the zero-secret boundary invariants.
type SecuritySummary struct {
	SandboxCredentialsCount int    `json:"sandboxCredentialsCount"`
	SnapshotSecretsCount    int    `json:"snapshotSecretsCount"`
	PolicyFixturePassed     int    `json:"policyFixturePassed"`
	PolicyFixtureTotal      int    `json:"policyFixtureTotal"`
	OIDCActorJWTPercent     int    `json:"oidcActorJwtPercent"`
	AllowedCount            int    `json:"allowedCount"`
	RefusedCount            int    `json:"refusedCount"`
	RedactedCount           int    `json:"redactedCount"`
	GatewayName             string `json:"gatewayName"`
	GatewayHash             string `json:"gatewayHash"`
}

// DriftStatus reflects the PlatformAgent AXGatewayDrifted condition.
type DriftStatus struct {
	Drifted            bool   `json:"drifted"`
	Reason             string `json:"reason"`
	Message            string `json:"message"`
	LastTransitionTime string `json:"lastTransitionTime,omitempty"`
}

// TaskItem represents one tile in the interactive AX fleet matrix.
type TaskItem struct {
	Name          string `json:"name"`
	Atespace      string `json:"atespace"`
	State         string `json:"state"` // Running, Suspended, Starting, Suspending, Failed, Drifted
	Actor         string `json:"actor"`
	ActorUID      string `json:"actorUid,omitempty"`
	Age           string `json:"age"`
	Mode          string `json:"mode"` // shared, session, ephemeral
	WorkerPod     string `json:"workerPod,omitempty"`
	Gateway       string `json:"gateway,omitempty"`
	GatewayHash   string `json:"gatewayHash,omitempty"`
	LastWakeAt    string `json:"lastWakeAt,omitempty"`
	LastSuspendAt string `json:"lastSuspendAt,omitempty"`
	Drifted       bool   `json:"drifted,omitempty"`
}

// TaskDetail holds rich task metadata returned by GET /api/task?name=<task>.
type TaskDetail struct {
	TaskItem
	UID        string          `json:"uid,omitempty"`
	Template   string          `json:"template,omitempty"`
	SessionID  string          `json:"sessionId,omitempty"`
	Image      string          `json:"image,omitempty"`
	Resources  string          `json:"resources,omitempty"`
	Conditions []TaskCondition `json:"conditions,omitempty"`
}

// TaskCondition is one status condition from ax describe task.
type TaskCondition struct {
	Type    string `json:"type"`
	Status  string `json:"status"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

// ProxyEvent is a sanitized allow, refuse, or redact event from the out-of-sandbox proxies.
type ProxyEvent struct {
	Timestamp     string  `json:"timestamp"`
	Source        string  `json:"source"`   // kube-proxy or credential-proxy
	Decision      string  `json:"decision"` // ALLOWED, REFUSED, REDACTED
	StatusCode    int     `json:"statusCode"`
	Method        string  `json:"method"`
	Resource      string  `json:"resource"`
	Actor         string  `json:"actor"`
	ActorUID      string  `json:"actorUid,omitempty"`
	Authenticator string  `json:"authenticator,omitempty"`
	Reason        string  `json:"reason,omitempty"`
	DurationMs    float64 `json:"durationMs,omitempty"`
}

// inferTaskMode classifies a task into shared, session, or ephemeral mode.
func inferTaskMode(name string) string {
	switch {
	case name == "platform-agent":
		return "shared"
	case strings.HasPrefix(name, "session-"), strings.HasPrefix(name, "platform-agent-s-"):
		return "session"
	default:
		return "ephemeral"
	}
}

// normalizeTaskState maps raw AX state strings to canonical UI states.
func normalizeTaskState(raw string, drifted bool) string {
	if drifted {
		return "Drifted"
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "running", "ready", "active":
		return "Running"
	case "suspended", "checkpointed", "stopped":
		return "Suspended"
	case "starting", "resuming", "pending", "creating":
		return "Starting"
	case "suspending", "checkpointing", "stopping":
		return "Suspending"
	case "failed", "error", "crashloopbackoff":
		return "Failed"
	default:
		if raw == "" {
			return "Suspended"
		}
		return raw
	}
}

// sortTasks orders tasks deterministically: platform-agent first, session-* next,
// cluster-agent-001..N numerically, and remaining tasks alphabetically.
func sortTasks(tasks []TaskItem) {
	sort.Slice(tasks, func(i, j int) bool {
		a, b := tasks[i].Name, tasks[j].Name
		ra, rb := taskRank(a), taskRank(b)
		if ra != rb {
			return ra < rb
		}
		if strings.HasPrefix(a, "cluster-agent-") && strings.HasPrefix(b, "cluster-agent-") {
			na, errA := strconv.Atoi(strings.TrimPrefix(a, "cluster-agent-"))
			nb, errB := strconv.Atoi(strings.TrimPrefix(b, "cluster-agent-"))
			if errA == nil && errB == nil && na != nb {
				return na < nb
			}
		}
		return a < b
	})
}

func taskRank(name string) int {
	switch {
	case name == "platform-agent":
		return 0
	case strings.HasPrefix(name, "session-"), strings.HasPrefix(name, "platform-agent-s-"):
		return 1
	case strings.HasPrefix(name, "cluster-agent-"):
		return 2
	default:
		return 3
	}
}
