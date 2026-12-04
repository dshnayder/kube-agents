package axgrants

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

const (
	defaultLazyInitialAttempts = 3
	defaultLazyInitialBackoff  = 100 * time.Millisecond
)

// KeyValueBinder opens a named JetStream KV bucket.
// jetstream.JetStream satisfies this interface.
type KeyValueBinder interface {
	KeyValue(ctx context.Context, bucket string) (jetstream.KeyValue, error)
}

// LazyKVOption configures a LazyKV wrapper.
type LazyKVOption func(*lazyKVOptions)

type lazyKVOptions struct {
	initialAttempts int
	initialBackoff  time.Duration
	initialKV       jetstream.KeyValue
	logger          *slog.Logger
}

// WithInitialAttempts sets how many times BindLazyKV tries to open the bucket at startup.
func WithInitialAttempts(n int) LazyKVOption {
	return func(o *lazyKVOptions) {
		if n > 0 {
			o.initialAttempts = n
		}
	}
}

// WithInitialBackoff sets the wait duration between BindLazyKV startup retries.
func WithInitialBackoff(d time.Duration) LazyKVOption {
	return func(o *lazyKVOptions) {
		if d >= 0 {
			o.initialBackoff = d
		}
	}
}

// WithInitialKV seeds LazyKV with an already-bound JetStream KV handle.
func WithInitialKV(kv jetstream.KeyValue) LazyKVOption {
	return func(o *lazyKVOptions) {
		o.initialKV = kv
	}
}

// WithLogger attaches a structured logger to LazyKV.
func WithLogger(log *slog.Logger) LazyKVOption {
	return func(o *lazyKVOptions) {
		o.logger = log
	}
}

// LazyKV wraps a JetStream KV bucket and binds it on demand.
// If startup binding fails due to transient NATS permissions or bucket creation lag,
// subsequent Put, Get, or Delete calls bind automatically without a process restart.
type LazyKV struct {
	binder KeyValueBinder
	bucket string
	logger *slog.Logger

	mu sync.RWMutex
	kv jetstream.KeyValue
}

var _ jetstream.KeyValue = (*LazyKV)(nil)

// NewLazyKV returns an unbound (or pre-seeded) LazyKV for bucket.
func NewLazyKV(binder KeyValueBinder, bucket string, opts ...LazyKVOption) *LazyKV {
	if bucket == "" {
		bucket = DefaultKVBucket
	}
	cfg := lazyKVOptions{
		initialAttempts: defaultLazyInitialAttempts,
		initialBackoff:  defaultLazyInitialBackoff,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return &LazyKV{
		binder: binder,
		bucket: bucket,
		logger: cfg.logger,
		kv:     cfg.initialKV,
	}
}

// BindLazyKV creates a LazyKV and tries to open bucket with bounded startup retries.
// It always returns a usable LazyKV even when startup binding fails, so later calls
// recover automatically when the bucket becomes accessible.
func BindLazyKV(ctx context.Context, binder KeyValueBinder, bucket string, opts ...LazyKVOption) (*LazyKV, error) {
	cfg := lazyKVOptions{
		initialAttempts: defaultLazyInitialAttempts,
		initialBackoff:  defaultLazyInitialBackoff,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	l := NewLazyKV(binder, bucket, opts...)
	var lastErr error
	for attempt := 0; attempt < cfg.initialAttempts; attempt++ {
		if _, err := l.resolve(ctx); err == nil {
			return l, nil
		} else {
			lastErr = err
		}
		if attempt+1 >= cfg.initialAttempts || ctx.Err() != nil {
			break
		}
		if cfg.initialBackoff > 0 {
			timer := time.NewTimer(cfg.initialBackoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return l, ctx.Err()
			case <-timer.C:
			}
		}
	}
	return l, lastErr
}

// Bound reports whether LazyKV currently holds a bound JetStream KV handle.
func (l *LazyKV) Bound() bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.kv != nil
}

func (l *LazyKV) resolve(ctx context.Context) (jetstream.KeyValue, error) {
	l.mu.RLock()
	kv := l.kv
	l.mu.RUnlock()
	if kv != nil {
		return kv, nil
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.kv != nil {
		return l.kv, nil
	}
	if l.binder == nil {
		return nil, fmt.Errorf("bind jetstream kv bucket %s: binder is nil", l.bucket)
	}
	kv, err := l.binder.KeyValue(ctx, l.bucket)
	if err != nil {
		return nil, fmt.Errorf("bind jetstream kv bucket %s: %w", l.bucket, err)
	}
	l.kv = kv
	if l.logger != nil {
		l.logger.Info("bound JetStream KV bucket", "bucket", l.bucket)
	}
	return kv, nil
}

func (l *LazyKV) resetIfBucketMissing(kv jetstream.KeyValue, err error) {
	if !errors.Is(err, jetstream.ErrBucketNotFound) {
		return
	}
	l.mu.Lock()
	if l.kv == kv {
		l.kv = nil
	}
	l.mu.Unlock()
}

// Bucket returns the configured JetStream KV bucket name.
func (l *LazyKV) Bucket() string {
	return l.bucket
}

func (l *LazyKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	kv, err := l.resolve(ctx)
	if err != nil {
		return nil, err
	}
	entry, err := kv.Get(ctx, key)
	l.resetIfBucketMissing(kv, err)
	return entry, err
}

func (l *LazyKV) GetRevision(ctx context.Context, key string, revision uint64) (jetstream.KeyValueEntry, error) {
	kv, err := l.resolve(ctx)
	if err != nil {
		return nil, err
	}
	entry, err := kv.GetRevision(ctx, key, revision)
	l.resetIfBucketMissing(kv, err)
	return entry, err
}

func (l *LazyKV) Put(ctx context.Context, key string, value []byte) (uint64, error) {
	kv, err := l.resolve(ctx)
	if err != nil {
		return 0, err
	}
	rev, err := kv.Put(ctx, key, value)
	l.resetIfBucketMissing(kv, err)
	return rev, err
}

func (l *LazyKV) PutString(ctx context.Context, key string, value string) (uint64, error) {
	kv, err := l.resolve(ctx)
	if err != nil {
		return 0, err
	}
	rev, err := kv.PutString(ctx, key, value)
	l.resetIfBucketMissing(kv, err)
	return rev, err
}

func (l *LazyKV) Create(ctx context.Context, key string, value []byte, opts ...jetstream.KVCreateOpt) (uint64, error) {
	kv, err := l.resolve(ctx)
	if err != nil {
		return 0, err
	}
	rev, err := kv.Create(ctx, key, value, opts...)
	l.resetIfBucketMissing(kv, err)
	return rev, err
}

func (l *LazyKV) Update(ctx context.Context, key string, value []byte, revision uint64) (uint64, error) {
	kv, err := l.resolve(ctx)
	if err != nil {
		return 0, err
	}
	rev, err := kv.Update(ctx, key, value, revision)
	l.resetIfBucketMissing(kv, err)
	return rev, err
}

func (l *LazyKV) Delete(ctx context.Context, key string, opts ...jetstream.KVDeleteOpt) error {
	kv, err := l.resolve(ctx)
	if err != nil {
		return err
	}
	err = kv.Delete(ctx, key, opts...)
	l.resetIfBucketMissing(kv, err)
	return err
}

func (l *LazyKV) Purge(ctx context.Context, key string, opts ...jetstream.KVDeleteOpt) error {
	kv, err := l.resolve(ctx)
	if err != nil {
		return err
	}
	err = kv.Purge(ctx, key, opts...)
	l.resetIfBucketMissing(kv, err)
	return err
}

func (l *LazyKV) Watch(ctx context.Context, keys string, opts ...jetstream.WatchOpt) (jetstream.KeyWatcher, error) {
	kv, err := l.resolve(ctx)
	if err != nil {
		return nil, err
	}
	w, err := kv.Watch(ctx, keys, opts...)
	l.resetIfBucketMissing(kv, err)
	return w, err
}

func (l *LazyKV) WatchAll(ctx context.Context, opts ...jetstream.WatchOpt) (jetstream.KeyWatcher, error) {
	kv, err := l.resolve(ctx)
	if err != nil {
		return nil, err
	}
	w, err := kv.WatchAll(ctx, opts...)
	l.resetIfBucketMissing(kv, err)
	return w, err
}

func (l *LazyKV) WatchFiltered(ctx context.Context, keys []string, opts ...jetstream.WatchOpt) (jetstream.KeyWatcher, error) {
	kv, err := l.resolve(ctx)
	if err != nil {
		return nil, err
	}
	w, err := kv.WatchFiltered(ctx, keys, opts...)
	l.resetIfBucketMissing(kv, err)
	return w, err
}

func (l *LazyKV) Keys(ctx context.Context, opts ...jetstream.WatchOpt) ([]string, error) {
	kv, err := l.resolve(ctx)
	if err != nil {
		return nil, err
	}
	keys, err := kv.Keys(ctx, opts...)
	l.resetIfBucketMissing(kv, err)
	return keys, err
}

func (l *LazyKV) ListKeys(ctx context.Context, opts ...jetstream.WatchOpt) (jetstream.KeyLister, error) {
	kv, err := l.resolve(ctx)
	if err != nil {
		return nil, err
	}
	lister, err := kv.ListKeys(ctx, opts...)
	l.resetIfBucketMissing(kv, err)
	return lister, err
}

func (l *LazyKV) ListKeysFiltered(ctx context.Context, filters ...string) (jetstream.KeyLister, error) {
	kv, err := l.resolve(ctx)
	if err != nil {
		return nil, err
	}
	lister, err := kv.ListKeysFiltered(ctx, filters...)
	l.resetIfBucketMissing(kv, err)
	return lister, err
}

func (l *LazyKV) History(ctx context.Context, key string, opts ...jetstream.WatchOpt) ([]jetstream.KeyValueEntry, error) {
	kv, err := l.resolve(ctx)
	if err != nil {
		return nil, err
	}
	hist, err := kv.History(ctx, key, opts...)
	l.resetIfBucketMissing(kv, err)
	return hist, err
}

func (l *LazyKV) PurgeDeletes(ctx context.Context, opts ...jetstream.KVPurgeOpt) error {
	kv, err := l.resolve(ctx)
	if err != nil {
		return err
	}
	err = kv.PurgeDeletes(ctx, opts...)
	l.resetIfBucketMissing(kv, err)
	return err
}

func (l *LazyKV) Status(ctx context.Context) (jetstream.KeyValueStatus, error) {
	kv, err := l.resolve(ctx)
	if err != nil {
		return nil, err
	}
	st, err := kv.Status(ctx)
	l.resetIfBucketMissing(kv, err)
	return st, err
}
