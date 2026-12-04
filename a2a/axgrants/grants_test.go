package axgrants

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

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
		Bucket: DefaultKVBucket,
	})
	if err != nil {
		t.Fatalf("create kv bucket: %v", err)
	}
	return kv
}

func waitUntil(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestKeyValidation(t *testing.T) {
	valid := []string{
		"550e8400-e29b-41d4-a716-446655440000",
		"actor_1",
		"actor.1-2",
		"ABC123",
	}
	for _, uid := range valid {
		got, err := Key(uid)
		if err != nil {
			t.Errorf("Key(%q) returned error: %v", uid, err)
			continue
		}
		if want := KVPrefix + uid; got != want {
			t.Errorf("Key(%q) = %q, want %q", uid, got, want)
		}
	}

	invalid := []string{
		"",
		" ",
		"actor/1",
		"actor*",
		"actor>",
		"actor 1",
		".leading",
		"trailing.",
		"double..dot",
	}
	for _, uid := range invalid {
		if got, err := Key(uid); err == nil {
			t.Errorf("Key(%q) = %q, want error", uid, got)
		}
	}
}

func TestGrantExpired(t *testing.T) {
	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	if !(Grant{}).Expired(base) {
		t.Error("zero ExpiresAt must be expired")
	}
	g := Grant{ExpiresAt: base.Add(time.Minute)}
	if g.Expired(base) {
		t.Error("grant before ExpiresAt must not be expired")
	}
	if !g.Expired(base.Add(time.Minute)) {
		t.Error("grant at ExpiresAt must be expired")
	}
	if !g.Expired(base.Add(2 * time.Minute)) {
		t.Error("grant after ExpiresAt must be expired")
	}
}

func TestPutDeleteAndWatcherSync(t *testing.T) {
	ctx := context.Background()
	kv := startTestKV(t)
	now := time.Now().UTC()

	// Deleting a missing key succeeds.
	if err := Delete(ctx, kv, "missing-uid"); err != nil {
		t.Fatalf("Delete missing key: %v", err)
	}

	// Pre-populate one grant before starting the watcher.
	initial := Grant{
		ActorUID:      "uid-initial",
		TaskName:      "platform-agent",
		SessionID:     "sess-1",
		Atespace:      "default",
		TargetCluster: "gke_proj_us-central1_c1",
		Namespace:     "default",
		Profile:       "platform",
		ExpiresAt:     now.Add(time.Hour),
	}
	if err := Put(ctx, kv, initial); err != nil {
		t.Fatalf("Put initial: %v", err)
	}

	w := NewWatcher(kv)
	if w.Ready() {
		t.Fatal("watcher must not be ready before Start")
	}
	if _, ok, reason := w.Lookup("uid-initial", now); ok || !strings.Contains(reason, "not ready") {
		t.Fatalf("Lookup before Start = (%v, %q), want not ready", ok, reason)
	}

	if err := w.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })

	waitUntil(t, "watcher ready", w.Ready)

	got, ok, reason := w.Lookup("uid-initial", now)
	if !ok || reason != "" {
		t.Fatalf("Lookup initial = (%v, %q), want ok", ok, reason)
	}
	if got.TaskName != initial.TaskName || got.TargetCluster != initial.TargetCluster || got.Namespace != initial.Namespace {
		t.Errorf("Lookup initial = %+v, want %+v", got, initial)
	}

	// Missing UID fails closed.
	if _, ok, reason := w.Lookup("uid-unknown", now); ok || !strings.Contains(reason, "no active") {
		t.Fatalf("Lookup unknown = (%v, %q), want not found", ok, reason)
	}

	// Live Put appears in watcher.
	live := Grant{
		ActorUID:  "uid-live",
		TaskName:  "platform-agent-s-123",
		ExpiresAt: now.Add(5 * time.Minute),
	}
	if err := Put(ctx, kv, live); err != nil {
		t.Fatalf("Put live: %v", err)
	}
	waitUntil(t, "live grant visible", func() bool {
		_, ok, _ := w.Lookup("uid-live", now)
		return ok
	})

	// Expired check fails closed.
	if _, ok, reason := w.Lookup("uid-live", now.Add(10*time.Minute)); ok || !strings.Contains(reason, "expired") {
		t.Fatalf("Lookup expired = (%v, %q), want expired", ok, reason)
	}

	// Live Delete removes grant from watcher.
	if err := Delete(ctx, kv, "uid-live"); err != nil {
		t.Fatalf("Delete live: %v", err)
	}
	waitUntil(t, "live grant deleted", func() bool {
		_, ok, _ := w.Lookup("uid-live", now)
		return !ok
	})

	// Closing watcher marks it not ready (fail closed).
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if w.Ready() {
		t.Fatal("watcher must not be ready after Close")
	}
	if _, ok, _ := w.Lookup("uid-initial", now); ok {
		t.Fatal("Lookup after Close must fail closed")
	}
}
