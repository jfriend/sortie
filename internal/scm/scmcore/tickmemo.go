package scmcore

import (
	"context"
	"fmt"
	"sync"
)

// tickMemo carries one reconcile tick's successfully fetched raw
// paginated reads, keyed by the namespace and identity the fetching
// adapter passes. It lives in the request context the tick creates, so
// no adapter state outlives the tick. Failures are never stored.
type tickMemo struct {
	mu     sync.Mutex
	values map[string]any
}

type tickMemoKey struct{}

// WithTickMemo returns a context carrying a fresh tick memo. Adapters
// that fetch the same raw paginated data in several filtered views
// share one fetch per tick through [MemoOnce].
func WithTickMemo(ctx context.Context) context.Context {
	return context.WithValue(ctx, tickMemoKey{}, &tickMemo{values: map[string]any{}})
}

// MemoOnce returns the cached value for key when the tick already
// fetched one, and otherwise runs fetch, caches a successful result,
// and returns it. Without a tick memo in ctx it runs fetch directly.
func MemoOnce[T any](ctx context.Context, key string, fetch func() (T, error)) (T, error) {
	memo, ok := ctx.Value(tickMemoKey{}).(*tickMemo)
	if !ok || memo == nil {
		return fetch()
	}
	memo.mu.Lock()
	defer memo.mu.Unlock()
	if cached, ok := memo.values[key]; ok {
		if value, ok := cached.(T); ok {
			return value, nil
		}
		return *new(T), fmt.Errorf("scmcore: tick memo key %q holds another type", key)
	}
	value, err := fetch()
	if err != nil {
		return value, err
	}
	memo.values[key] = value
	return value, nil
}

// Forget drops the cached value for key, so the next [MemoOnce] for it
// fetches again. A write that changes the underlying resource (a merge)
// uses it to keep later reads in the same tick honest. Without a tick
// memo in ctx it does nothing.
func Forget(ctx context.Context, key string) {
	memo, ok := ctx.Value(tickMemoKey{}).(*tickMemo)
	if !ok || memo == nil {
		return
	}
	memo.mu.Lock()
	defer memo.mu.Unlock()
	delete(memo.values, key)
}
