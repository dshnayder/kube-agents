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
	"embed"
	"encoding/json"
	"io/fs"
	"log"
	"net"
	"net/http"
	"sync"
	"time"
)

//go:embed static/*
var staticFiles embed.FS

// Strict CSP and security headers applied to every response.
const (
	cspHeaderValue = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; object-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'"
)

// BoardServer serves the read-only live AX status dashboard and SSE stream.
//
// TODO(security): This server is a local loopback-only (127.0.0.1) read-only
// demo board with zero state-mutating endpoints and no user accounts, so OIDC
// session cookies and CSRF tokens are intentionally omitted. If ever exposed
// beyond loopback, place it behind an authenticated identity-aware proxy.
type BoardServer struct {
	collector Collector
	interval  time.Duration

	mu       sync.RWMutex
	snapshot Snapshot
	hasSnap  bool
	subs     map[chan []byte]struct{}
	limiter  *ipRateLimiter
}

// NewBoardServer creates a BoardServer backed by collector.
func NewBoardServer(collector Collector, interval time.Duration) *BoardServer {
	if interval <= 0 {
		interval = 2 * time.Second
	}
	return &BoardServer{
		collector: collector,
		interval:  interval,
		subs:      make(map[chan []byte]struct{}),
		limiter:   newIPRateLimiter(30, 60), // 30 req/s steady, burst 60 per IP
	}
}

// StartPoller performs an immediate collection and refreshes periodically until ctx is done.
func (s *BoardServer) StartPoller(ctx context.Context) {
	s.refresh(ctx)
	go func() {
		ticker := time.NewTicker(s.interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.refresh(ctx)
			}
		}
	}()
}

func (s *BoardServer) refresh(ctx context.Context) {
	snap, err := s.collector.Collect(ctx)
	if err != nil {
		log.Printf("snapshot poll error: %v", err)
		return
	}
	payload, err := json.Marshal(snap)
	if err != nil {
		log.Printf("snapshot marshal error: %v", err)
		return
	}

	s.mu.Lock()
	s.snapshot = snap
	s.hasSnap = true
	for ch := range s.subs {
		select {
		case ch <- payload:
		default:
			// Drop stale frame for slow SSE client.
		}
	}
	s.mu.Unlock()
}

// Handler returns the hardened HTTP handler for the board.
func (s *BoardServer) Handler() http.Handler {
	mux := http.NewServeMux()

	staticSub, err := fs.Sub(staticFiles, "static")
	if err != nil {
		panic(err)
	}
	fileServer := http.FileServer(http.FS(staticSub))

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		data, readErr := staticFiles.ReadFile("static/index.html")
		if readErr != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(data)
	})
	mux.Handle("/static/", http.StripPrefix("/static/", fileServer))
	mux.HandleFunc("/api/snapshot", s.handleSnapshot)
	mux.HandleFunc("/api/events", s.handleEvents)
	mux.HandleFunc("/api/task", s.handleTaskDetail)

	return s.securityMiddleware(mux)
}

func (s *BoardServer) securityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Strict security headers on every response.
		h := w.Header()
		h.Set("Content-Security-Policy", cspHeaderValue)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		h.Set("Cache-Control", "no-store")

		// Read-only allowlist: permit GET and HEAD only.
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			h.Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Rate limit API endpoints per remote IP.
		if len(r.URL.Path) >= 5 && r.URL.Path[:5] == "/api/" {
			ip := remoteIP(r.RemoteAddr)
			if !s.limiter.Allow(ip) {
				http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
				return
			}
		}

		next.ServeHTTP(w, r)
	})
}

func (s *BoardServer) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	has := s.hasSnap
	snap := s.snapshot
	s.mu.RUnlock()

	if !has {
		s.refresh(r.Context())
		s.mu.RLock()
		snap = s.snapshot
		s.mu.RUnlock()
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	enc := json.NewEncoder(w)
	_ = enc.Encode(snap)
}

func (s *BoardServer) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Connection", "keep-alive")

	ch := make(chan []byte, 4)
	s.mu.Lock()
	s.subs[ch] = struct{}{}
	var initial []byte
	if s.hasSnap {
		initial, _ = json.Marshal(s.snapshot)
	}
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		delete(s.subs, ch)
		s.mu.Unlock()
	}()

	if len(initial) > 0 {
		_, _ = w.Write([]byte("event: snapshot\ndata: "))
		_, _ = w.Write(initial)
		_, _ = w.Write([]byte("\n\n"))
		flusher.Flush()
	}

	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case data := <-ch:
			_, _ = w.Write([]byte("event: snapshot\ndata: "))
			_, _ = w.Write(data)
			_, _ = w.Write([]byte("\n\n"))
			flusher.Flush()
		case <-heartbeat.C:
			_, _ = w.Write([]byte(": keep-alive\n\n"))
			flusher.Flush()
		}
	}
}

func (s *BoardServer) handleTaskDetail(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	if err := ValidateTaskName(name); err != nil {
		http.Error(w, "invalid task name", http.StatusBadRequest)
		return
	}

	detail, err := s.collector.DescribeTask(r.Context(), name)
	if err != nil {
		http.Error(w, "task not found", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(detail)
}

func remoteIP(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return remoteAddr
	}
	return host
}

// ipRateLimiter is a lightweight stdlib token-bucket rate limiter per client IP.
type ipRateLimiter struct {
	mu      sync.Mutex
	rate    float64
	burst   float64
	buckets map[string]*tokenBucket
}

type tokenBucket struct {
	tokens float64
	last   time.Time
}

func newIPRateLimiter(ratePerSec, burst float64) *ipRateLimiter {
	return &ipRateLimiter{
		rate:    ratePerSec,
		burst:   burst,
		buckets: make(map[string]*tokenBucket),
	}
}

func (l *ipRateLimiter) Allow(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := time.Now()
	b, ok := l.buckets[ip]
	if !ok {
		if len(l.buckets) > 1024 {
			// Bound memory under synthetic IP churn.
			l.buckets = make(map[string]*tokenBucket)
		}
		l.buckets[ip] = &tokenBucket{tokens: l.burst - 1, last: now}
		return true
	}

	elapsed := now.Sub(b.last).Seconds()
	b.tokens += elapsed * l.rate
	if b.tokens > l.burst {
		b.tokens = l.burst
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}
