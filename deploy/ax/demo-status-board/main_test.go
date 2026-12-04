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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMockSnapshotSchemaAndBurstAnimation(t *testing.T) {
	mock := NewMockCollector("kage-adc", "default")
	snap1, err := mock.Collect(context.Background())
	if err != nil {
		t.Fatalf("Collect(1) error: %v", err)
	}
	if snap1.Fleet.Total != 251 {
		t.Fatalf("Fleet.Total = %d, want 251", snap1.Fleet.Total)
	}
	if len(snap1.Tasks) != 251 {
		t.Fatalf("len(Tasks) = %d, want 251", len(snap1.Tasks))
	}
	if snap1.WorkerPool.TotalWorkers != 3 || snap1.WorkerPool.ReadyWorkers != 3 {
		t.Fatalf("WorkerPool ready/total = %d/%d, want 3/3", snap1.WorkerPool.ReadyWorkers, snap1.WorkerPool.TotalWorkers)
	}
	if snap1.WorkerPool.ConsolidationPercent < 95.0 {
		t.Fatalf("ConsolidationPercent = %.1f, want >= 95.0", snap1.WorkerPool.ConsolidationPercent)
	}
	if snap1.Security.SandboxCredentialsCount != 0 || snap1.Security.PolicyFixturePassed != 205 {
		t.Fatalf("unexpected Security summary: %+v", snap1.Security)
	}
	if len(snap1.ProxyEvents) == 0 {
		t.Fatal("expected non-empty ProxyEvents in mock mode")
	}

	// Verify burst animation rotates active cluster agents across ticks.
	snap2, err := mock.Collect(context.Background())
	if err != nil {
		t.Fatalf("Collect(2) error: %v", err)
	}
	active1 := runningNames(snap1.Tasks)
	active2 := runningNames(snap2.Tasks)
	if active1 == active2 {
		t.Fatalf("expected mock burst animation to rotate running tasks between ticks, both had %q", active1)
	}
}

func runningNames(tasks []TaskItem) string {
	var names []string
	for _, task := range tasks {
		if task.State == "Running" {
			names = append(names, task.Name)
		}
	}
	return strings.Join(names, ",")
}

func TestSecurityHeadersAndReadOnlyEnforcement(t *testing.T) {
	board := NewBoardServer(NewMockCollector("kage-adc", "default"), time.Second)
	handler := board.Handler()

	for _, path := range []string{"/", "/static/app.js", "/api/snapshot"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", path, rec.Code)
		}
		csp := rec.Header().Get("Content-Security-Policy")
		if !strings.Contains(csp, "default-src 'self'") || !strings.Contains(csp, "frame-ancestors 'none'") || strings.Contains(csp, "unsafe-inline") {
			t.Fatalf("GET %s weak CSP header: %q", path, csp)
		}
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("GET %s X-Content-Type-Options = %q, want nosniff", path, got)
		}
		if got := rec.Header().Get("Referrer-Policy"); got != "no-referrer" {
			t.Fatalf("GET %s Referrer-Policy = %q, want no-referrer", path, got)
		}
		if got := rec.Header().Get("X-Frame-Options"); got != "DENY" {
			t.Fatalf("GET %s X-Frame-Options = %q, want DENY", path, got)
		}
	}

	// Mutating methods must be rejected with 405 Method Not Allowed.
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch} {
		req := httptest.NewRequest(method, "/api/snapshot", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s /api/snapshot status = %d, want 405", method, rec.Code)
		}
	}
}

func TestTaskDetailValidationAndResponse(t *testing.T) {
	board := NewBoardServer(NewMockCollector("kage-adc", "default"), time.Second)
	handler := board.Handler()

	// Seed snapshot first.
	seedRec := httptest.NewRecorder()
	handler.ServeHTTP(seedRec, httptest.NewRequest(http.MethodGet, "/api/snapshot", nil))

	// Reject shell injection / traversal payloads.
	for _, bad := range []string{"", "../etc/passwd", "platform-agent;id", "a$(whoami)", "UPPER_CASE"} {
		req := httptest.NewRequest(http.MethodGet, "/api/task?name="+bad, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("GET /api/task?name=%q status = %d, want 400", bad, rec.Code)
		}
	}

	// Valid task returns JSON detail.
	req := httptest.NewRequest(http.MethodGet, "/api/task?name=platform-agent", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/task?name=platform-agent status = %d, want 200", rec.Code)
	}
	var detail TaskDetail
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("unmarshal TaskDetail: %v", err)
	}
	if detail.Name != "platform-agent" || detail.ActorUID == "" {
		t.Fatalf("unexpected TaskDetail: %+v", detail)
	}
}

func TestStaticAssetsHaveZeroUnsafeDOMSinks(t *testing.T) {
	forbidden := []string{
		"innerHTML",
		"outerHTML",
		"insertAdjacentHTML",
		"document.write",
		"eval(",
		"onclick=",
		"onerror=",
		"onload=",
	}
	for _, path := range []string{"static/index.html", "static/app.js"} {
		data, err := staticFiles.ReadFile(path)
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", path, err)
		}
		text := string(data)
		for _, sink := range forbidden {
			if strings.Contains(text, sink) {
				t.Fatalf("%s contains forbidden unsafe DOM/script sink %q", path, sink)
			}
		}
	}

	htmlData, _ := staticFiles.ReadFile("static/index.html")
	// Verify the only <script> tag loads external /static/app.js (no inline script body).
	if strings.Contains(string(htmlData), "<script>") {
		t.Fatal("static/index.html must not contain inline <script> blocks")
	}
}

func TestLiveConfigValidation(t *testing.T) {
	good := LiveConfig{
		KubeContext:    "kage-adc",
		Atespace:       "default",
		AteNamespace:   "ate-system",
		AgentNamespace: "kubeagents-system",
		AgentName:      "platform-agent",
		WorkerPool:     "gvisor-pool",
	}
	if err := good.Validate(); err != nil {
		t.Fatalf("expected valid config, got: %v", err)
	}

	bad := good
	bad.KubeContext = "kage-adc; rm -rf /"
	if err := bad.Validate(); err == nil {
		t.Fatal("expected invalid kube-context to fail validation")
	}
}

func TestParsersWithLiveFixtures(t *testing.T) {
	tasksRaw := `NAME                ATESPACE   STATE       ACTOR               AGE
platform-agent      default    Suspended   platform-agent      1d
cluster-agent-002   default    Running     cluster-agent-002   15d
cluster-agent-001   default    Suspended   cluster-agent-001   15d
`
	tasks := parseAXTasksTable(tasksRaw)
	sortTasks(tasks)
	if len(tasks) != 3 {
		t.Fatalf("len(tasks) = %d, want 3", len(tasks))
	}
	if tasks[0].Name != "platform-agent" || tasks[1].Name != "cluster-agent-001" || tasks[2].Name != "cluster-agent-002" {
		t.Fatalf("unexpected task order: %+v", tasks)
	}

	ateletRaw := `{"time":"2026-12-04T20:29:01Z","level":"INFO","msg":"Handle RPC","method":"/atelet.Atelet/Start","req":{"worker_pod_uid":"ec075a15-39ce-4d43-a5fe-c75a586fb22b","actor_name":"cluster-agent-002","actor_uid":"434303e7-3808-4c8a-b71b-5c61c00bd173"}}`
	states := parseAteletLogs(ateletRaw)
	st, ok := states["cluster-agent-002"]
	if !ok || st.workerPodUID != "ec075a15-39ce-4d43-a5fe-c75a586fb22b" || st.actorUID != "434303e7-3808-4c8a-b71b-5c61c00bd173" {
		t.Fatalf("unexpected atelet state: %+v", st)
	}

	proxyRaw := `{"time":"2026-12-04T18:20:54Z","level":"WARN","msg":"k8s-api-proxy request","outcome":"refused","status_code":403,"http_method":"GET","path":"/api/v1/nodes","duration_ms":0.56,"rejection_reason":"caller.ax-task-grant","caller_username":"actor/default/platform-agent","caller_uid":"82d331b7-cc82-4836-89a2-2fbdbf08140e","caller_authenticator":"jwt"}
{"time":"2026-12-04T20:18:38Z","level":"INFO","msg":"k8s-api-proxy request","outcome":"forwarded","status_code":200,"http_method":"GET","path":"/api/v1/nodes","duration_ms":16.8,"caller_username":"actor/default/session-s-7e8650bc907c","caller_uid":"0007eb59-febb-4895-b4d1-6942040365eb","caller_authenticator":"jwt"}`
	events := parseKubeProxyLogs(proxyRaw)
	if len(events) != 2 || events[0].Decision != "REFUSED" || events[1].Decision != "ALLOWED" {
		t.Fatalf("unexpected proxy events: %+v", events)
	}
}
