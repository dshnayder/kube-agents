package axgrants

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

type fakeKVBinder struct {
	mu    sync.Mutex
	kv    jetstream.KeyValue
	err   error
	calls atomic.Int32
}

func (f *fakeKVBinder) KeyValue(_ context.Context, _ string) (jetstream.KeyValue, error) {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	return f.kv, nil
}

func (f *fakeKVBinder) set(kv jetstream.KeyValue, err error) {
	f.mu.Lock()
	f.kv = kv
	f.err = err
	f.mu.Unlock()
}

func TestLazyKVPermissionsViolationRecovery(t *testing.T) {
	ctx := context.Background()
	realKV := startTestKV(t)
	binder := &fakeKVBinder{err: nats.ErrPermissionViolation}

	// Startup fails soft and returns a usable LazyKV.
	lazy, err := BindLazyKV(
		ctx,
		binder,
		DefaultKVBucket,
		WithInitialAttempts(2),
		WithInitialBackoff(time.Millisecond),
	)
	if !errors.Is(err, nats.ErrPermissionViolation) {
		t.Fatalf("BindLazyKV err = %v, want ErrPermissionViolation", err)
	}
	if lazy == nil {
		t.Fatal("BindLazyKV returned nil LazyKV")
	}
	if lazy.Bound() {
		t.Fatal("LazyKV must not be bound after startup permission violation")
	}
	if got := binder.calls.Load(); got != 2 {
		t.Fatalf("initial bind attempts = %d, want 2", got)
	}

	// Put fails closed while NATS still denies bucket access.
	grant := Grant{
		ActorUID:      "uid-lazy-1",
		TaskName:      "task-lazy-1",
		TargetCluster: "gke_proj_us-central1_c1",
		ExpiresAt:     time.Now().UTC().Add(time.Hour),
	}
	if err := Put(ctx, lazy, grant); !errors.Is(err, nats.ErrPermissionViolation) {
		t.Fatalf("Put while denied = %v, want ErrPermissionViolation", err)
	}
	if lazy.Bound() {
		t.Fatal("LazyKV must remain unbound after denied Put")
	}

	// Simulate NATS reload granting access to runtime-state.
	binder.set(realKV, nil)

	// Concurrent Put calls lazily bind once and succeed.
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			g := grant
			g.ActorUID = "uid-lazy-concurrent-" + string(rune('a'+idx))
			errs <- Put(ctx, lazy, g)
		}(i)
	}
	wg.Wait()
	close(errs)
	for perr := range errs {
		if perr != nil {
			t.Fatalf("concurrent Put after recovery failed: %v", perr)
		}
	}
	if !lazy.Bound() {
		t.Fatal("LazyKV must be bound after recovery")
	}
	// Only one additional bind call should happen after recovery (2 startup + 1 denied Put + 1 recovery = 4).
	if got := binder.calls.Load(); got != 4 {
		t.Fatalf("binder calls = %d, want 4", got)
	}

	// Get and Delete work transparently through LazyKV.
	key, err := Key("uid-lazy-concurrent-a")
	if err != nil {
		t.Fatalf("Key: %v", err)
	}
	if _, err := lazy.Get(ctx, key); err != nil {
		t.Fatalf("Get after recovery: %v", err)
	}
	if err := Delete(ctx, lazy, "uid-lazy-concurrent-a"); err != nil {
		t.Fatalf("Delete after recovery: %v", err)
	}
	if _, err := lazy.Get(ctx, key); !errors.Is(err, jetstream.ErrKeyNotFound) {
		t.Fatalf("Get after Delete = %v, want ErrKeyNotFound", err)
	}
}

type missingBucketKV struct {
	jetstream.KeyValue
}

func (missingBucketKV) Put(context.Context, string, []byte) (uint64, error) {
	return 0, jetstream.ErrBucketNotFound
}

func TestLazyKVRebindsAfterBucketNotFound(t *testing.T) {
	ctx := context.Background()
	realKV := startTestKV(t)
	binder := &fakeKVBinder{kv: missingBucketKV{KeyValue: realKV}}

	lazy, err := BindLazyKV(ctx, binder, DefaultKVBucket, WithInitialAttempts(1))
	if err != nil {
		t.Fatalf("BindLazyKV: %v", err)
	}
	if !lazy.Bound() {
		t.Fatal("expected initial bind to succeed")
	}

	grant := Grant{
		ActorUID:  "uid-rebind-1",
		TaskName:  "task-rebind-1",
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	}
	if err := Put(ctx, lazy, grant); !errors.Is(err, jetstream.ErrBucketNotFound) {
		t.Fatalf("Put on missing bucket = %v, want ErrBucketNotFound", err)
	}
	if lazy.Bound() {
		t.Fatal("LazyKV must clear cached handle after ErrBucketNotFound")
	}

	binder.set(realKV, nil)
	if err := Put(ctx, lazy, grant); err != nil {
		t.Fatalf("Put after bucket recreation failed: %v", err)
	}
	if !lazy.Bound() {
		t.Fatal("LazyKV must rebind after bucket recreation")
	}
}
