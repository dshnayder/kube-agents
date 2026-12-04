// Package axgrants stores and watches active AX actor_uid turn grants in NATS JetStream KV.
package axgrants

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

const (
	// KVPrefix is the JetStream KV key prefix for active AX actor grants.
	KVPrefix = "ax-grant."
	// KVWatchPattern matches all AX actor grant keys in JetStream KV.
	KVWatchPattern = KVPrefix + ">"
	// DefaultKVBucket is the default JetStream KV bucket for AX actor grants.
	DefaultKVBucket = "runtime-state"
)

var validActorUID = regexp.MustCompile(`\A[A-Za-z0-9._-]+\z`)

// Grant records an active turn authorization for one AX actor UID.
type Grant struct {
	ActorUID      string    `json:"actor_uid"`
	TaskName      string    `json:"task_name"`
	SessionID     string    `json:"session_id,omitempty"`
	Atespace      string    `json:"atespace,omitempty"`
	TargetCluster string    `json:"target_cluster,omitempty"`
	Namespace     string    `json:"namespace,omitempty"`
	Profile       string    `json:"profile,omitempty"`
	ExpiresAt     time.Time `json:"expires_at"`
}

// Key validates actorUID and returns its JetStream KV key.
func Key(actorUID string) (string, error) {
	if actorUID == "" {
		return "", errors.New("actor_uid is empty")
	}
	if !validActorUID.MatchString(actorUID) ||
		strings.HasPrefix(actorUID, ".") ||
		strings.HasSuffix(actorUID, ".") ||
		strings.Contains(actorUID, "..") {
		return "", fmt.Errorf("invalid actor_uid %q", actorUID)
	}
	return KVPrefix + actorUID, nil
}

// Expired reports whether the grant is expired at now.
func (g Grant) Expired(now time.Time) bool {
	return g.ExpiresAt.IsZero() || !now.Before(g.ExpiresAt)
}

// Put writes g to kv under the key for g.ActorUID.
func Put(ctx context.Context, kv jetstream.KeyValue, g Grant) error {
	if kv == nil {
		return errors.New("jetstream key-value store is nil")
	}
	key, err := Key(g.ActorUID)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(g)
	if err != nil {
		return fmt.Errorf("marshal AX grant: %w", err)
	}
	if _, err := kv.Put(ctx, key, raw); err != nil {
		return fmt.Errorf("put AX grant %s: %w", key, err)
	}
	return nil
}

// Delete removes the grant for actorUID from kv and ignores missing keys.
func Delete(ctx context.Context, kv jetstream.KeyValue, actorUID string) error {
	if kv == nil {
		return errors.New("jetstream key-value store is nil")
	}
	key, err := Key(actorUID)
	if err != nil {
		return err
	}
	if err := kv.Delete(ctx, key); err != nil && !errors.Is(err, jetstream.ErrKeyNotFound) {
		return fmt.Errorf("delete AX grant %s: %w", key, err)
	}
	return nil
}

// Watcher mirrors ax-grant.> keys from JetStream KV into a thread-safe map.
// It fails closed until the initial sync completes.
type Watcher struct {
	kv     jetstream.KeyValue
	ready  atomic.Bool
	mu     sync.RWMutex
	grants map[string]Grant

	stopMu  sync.Mutex
	started bool
	cancel  context.CancelFunc
	kw      jetstream.KeyWatcher
	done    chan struct{}
}

// NewWatcher returns a Watcher backed by kv.
func NewWatcher(kv jetstream.KeyValue) *Watcher {
	return &Watcher{
		kv:     kv,
		grants: make(map[string]Grant),
	}
}

// Start begins watching ax-grant.> from the configured KV store.
func (w *Watcher) Start(ctx context.Context) error {
	w.stopMu.Lock()
	kv := w.kv
	w.stopMu.Unlock()
	return w.StartWithKV(ctx, kv)
}

// StartWithKV binds kv and begins watching ax-grant.> updates.
func (w *Watcher) StartWithKV(ctx context.Context, kv jetstream.KeyValue) error {
	if kv == nil {
		return errors.New("jetstream key-value store is nil")
	}
	w.stopMu.Lock()
	defer w.stopMu.Unlock()
	if w.started {
		return errors.New("AX grants watcher is already started")
	}
	watchCtx, cancel := context.WithCancel(ctx)
	kw, err := kv.Watch(watchCtx, KVWatchPattern)
	if err != nil {
		cancel()
		return fmt.Errorf("watch %s: %w", KVWatchPattern, err)
	}
	w.kv = kv
	w.cancel = cancel
	w.kw = kw
	w.done = make(chan struct{})
	w.started = true
	go w.run(watchCtx, kw, w.done)
	return nil
}

func (w *Watcher) run(ctx context.Context, kw jetstream.KeyWatcher, done chan struct{}) {
	defer func() {
		w.ready.Store(false)
		_ = kw.Stop()
		close(done)
	}()
	updates := kw.Updates()
	for {
		select {
		case <-ctx.Done():
			return
		case entry, ok := <-updates:
			if !ok {
				return
			}
			if entry == nil {
				w.ready.Store(true)
				continue
			}
			w.apply(entry)
		}
	}
}

func (w *Watcher) apply(entry jetstream.KeyValueEntry) {
	actorUID := strings.TrimPrefix(entry.Key(), KVPrefix)
	if actorUID == "" || actorUID == entry.Key() {
		return
	}
	switch entry.Operation() {
	case jetstream.KeyValuePut:
		var g Grant
		if err := json.Unmarshal(entry.Value(), &g); err != nil {
			w.mu.Lock()
			delete(w.grants, actorUID)
			w.mu.Unlock()
			return
		}
		if g.ActorUID == "" {
			g.ActorUID = actorUID
		}
		w.mu.Lock()
		w.grants[actorUID] = g
		w.mu.Unlock()
	case jetstream.KeyValueDelete, jetstream.KeyValuePurge:
		w.mu.Lock()
		delete(w.grants, actorUID)
		w.mu.Unlock()
	}
}

// Close stops the watcher and waits for its goroutine to exit.
func (w *Watcher) Close() error {
	w.stopMu.Lock()
	cancel := w.cancel
	kw := w.kw
	done := w.done
	w.stopMu.Unlock()

	if cancel != nil {
		cancel()
	}
	var err error
	if kw != nil {
		err = kw.Stop()
	}
	if done != nil {
		<-done
	}
	w.ready.Store(false)
	return err
}

// Ready reports whether the watcher completed its initial KV sync.
func (w *Watcher) Ready() bool {
	return w.ready.Load()
}

// Lookup returns the active grant for actorUID at now, or a refusal reason.
func (w *Watcher) Lookup(actorUID string, now time.Time) (Grant, bool, string) {
	if !w.ready.Load() {
		return Grant{}, false, "AX grants watcher is not ready"
	}
	actorUID = strings.TrimSpace(actorUID)
	if actorUID == "" {
		return Grant{}, false, "actor_uid is empty"
	}
	w.mu.RLock()
	g, ok := w.grants[actorUID]
	w.mu.RUnlock()
	if !ok {
		return Grant{}, false, "no active AX grant for actor_uid"
	}
	if g.Expired(now) {
		return Grant{}, false, "AX grant is expired"
	}
	return g, true, ""
}
