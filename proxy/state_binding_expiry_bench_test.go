package proxy

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"
)

func BenchmarkStateBindingMemoryJSON(b *testing.B) {
	for _, size := range []int{128, 8192, defaultStateBindingMaxEntries} {
		for _, mode := range []string{"repeat", "fresh", "expiring"} {
			b.Run(fmt.Sprintf("entries=%d/%s", size, mode), func(b *testing.B) {
				clock := &stateBindingTestClock{now: time.Unix(0, 0)}
				store, err := newStateBindingStore(stateBindingStoreConfig{
					maxEntries: size, ttl: time.Duration(size) * time.Second, now: clock.Now,
				})
				if err != nil {
					b.Fatal(err)
				}
				owner := durableFixtureOwner()
				for i := range size {
					if r := store.bind(stateBindingTypeResponseID, fmt.Sprintf("resp-%d", i), owner); r.outcome != stateBindingLookupKnown {
						b.Fatal(r)
					}
					if mode == "expiring" {
						clock.Advance(time.Second)
					}
				}
				h := &ProxyHandler{stateBindings: store}
				h.stateBindingsOnce.Do(func() {})
				info := explicitRouteResponseInfo{routeID: owner.routeID, targetID: owner.targetID, publicID: "public", stateIdentity: owner.identity}
				body := stateExposureBenchmarkBody(1, 0)
				next := size
				b.ReportAllocs()
				for b.Loop() {
					if mode != "repeat" {
						body = stateExposureBenchmarkBody(1, next)
						next++
					}
					w := &stateExposureBenchmarkWriter{headers: make(http.Header)}
					resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(body))}
					if err := writeExplicitResponsesResponse(context.Background(), h, w, resp, info, nil, ""); err != nil || w.first.IsZero() {
						b.Fatalf("JSON exposure failed: %v", err)
					}
					if mode == "expiring" {
						clock.Advance(time.Second)
					}
				}
				var evictions, expirations uint64
				switch mode {
				case "fresh":
					evictions = uint64(b.N)
				case "expiring":
					expirations = uint64(b.N)
				}
				if len(store.entries) != size || store.evictions != evictions || store.expirations != expirations || store.collisions != 0 {
					b.Fatalf("entries=%d evictions=%d expirations=%d collisions=%d", len(store.entries), store.evictions, store.expirations, store.collisions)
				}
			})
		}
	}
}
