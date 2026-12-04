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
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	var (
		addr           = flag.String("addr", "127.0.0.1:8088", "HTTP listen address (loopback default)")
		kubeContext    = flag.String("kube-context", "kage-adc", "Kubernetes context for ax and kubectl")
		atespace       = flag.String("atespace", "default", "AX atespace name")
		ateNamespace   = flag.String("ate-namespace", "ate-system", "Kubernetes namespace for ATE workers")
		agentNamespace = flag.String("agent-namespace", "kubeagents-system", "Kubernetes namespace for PlatformAgent and proxies")
		agentName      = flag.String("agent-name", "platform-agent", "PlatformAgent resource name")
		workerPool     = flag.String("worker-pool", "gvisor-pool", "ATE WorkerPool name")
		interval       = flag.Duration("interval", 2*time.Second, "Snapshot polling interval")
		mockMode       = flag.Bool("mock", false, "Run with synthetic 251-agent fleet and burst animation")
		once           = flag.Bool("once", false, "Collect one snapshot, print JSON to stdout, and exit")
	)
	flag.Parse()

	var (
		collector Collector
		err       error
	)
	if *mockMode {
		collector = NewMockCollector(*kubeContext+" (mock)", *atespace)
	} else {
		collector, err = NewLiveCollector(LiveConfig{
			KubeContext:    *kubeContext,
			Atespace:       *atespace,
			AteNamespace:   *ateNamespace,
			AgentNamespace: *agentNamespace,
			AgentName:      *agentName,
			WorkerPool:     *workerPool,
			CmdTimeout:     10 * time.Second,
		})
		if err != nil {
			log.Fatalf("invalid configuration: %v", err)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *once {
		snap, collectErr := collector.Collect(ctx)
		if collectErr != nil {
			log.Fatalf("collect snapshot failed: %v", collectErr)
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if encErr := enc.Encode(snap); encErr != nil {
			log.Fatalf("encode snapshot failed: %v", encErr)
		}
		return
	}

	board := NewBoardServer(collector, *interval)
	board.StartPoller(ctx)

	httpServer := &http.Server{
		Addr:              *addr,
		Handler:           board.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
	}()

	modeLabel := "live (" + *kubeContext + ")"
	if *mockMode {
		modeLabel = "mock replay"
	}
	fmt.Printf("AX Fleet & Actor Status Board listening on http://%s [%s]\n", *addr, modeLabel)

	if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("server error: %v", err)
	}
}
