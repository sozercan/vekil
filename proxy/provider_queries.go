package proxy

import (
	"context"
	"iter"
	"sync"
	"sync/atomic"
)

const providerQueryConcurrency = 8

type providerQueryResult[T any] struct {
	value T
	err   error
}

func queryProviders[T any](
	ctx context.Context,
	providers []*providerRuntime,
	query func(context.Context, *providerRuntime) (T, error),
) iter.Seq2[*providerRuntime, providerQueryResult[T]] {
	return func(yield func(*providerRuntime, providerQueryResult[T]) bool) {
		ctx, cancel := context.WithCancel(ctx)
		var workers sync.WaitGroup
		defer workers.Wait()
		defer cancel()

		results := make([]chan providerQueryResult[T], len(providers))
		for i := range results {
			results[i] = make(chan providerQueryResult[T], 1)
		}
		var next atomic.Int64
		var failed atomic.Bool
		for range min(len(providers), providerQueryConcurrency) {
			workers.Go(func() {
				for !failed.Load() {
					index := int(next.Add(1)) - 1
					if index >= len(providers) {
						return
					}
					value, err := query(ctx, providers[index])
					if err != nil {
						failed.Store(true)
					}
					results[index] <- providerQueryResult[T]{value: value, err: err}
				}
			})
		}

		for i, provider := range providers {
			result := <-results[i]
			if !yield(provider, result) || result.err != nil {
				return
			}
		}
	}
}
