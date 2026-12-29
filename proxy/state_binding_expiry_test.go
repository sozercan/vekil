package proxy

import (
	"container/list"
	"math/rand/v2"
	"slices"
	"strconv"
	"testing"
	"time"
)

func checkStateBindingExpiryOrder(t *testing.T, store *stateBindingStore) {
	t.Helper()
	var prev *list.Element
	count := 0
	for elem := store.expiry.first; elem != nil; elem = bindingRecord(elem).later {
		r := bindingRecord(elem)
		if count >= len(store.entries) || store.entries[r.key] != elem || r.earlier != prev {
			t.Fatalf("invalid expiry links at position %d", count)
		}
		if prev != nil && r.expiresAt.Before(bindingRecord(prev).expiresAt) {
			t.Fatalf("deadlines out of order at position %d", count)
		}
		prev = elem
		count++
	}
	if count != len(store.entries) || store.expiry.last != prev {
		t.Fatalf("expiry index covers %d of %d entries or has a stale tail", count, len(store.entries))
	}
	if recent := store.expiry.recent; recent != nil && store.entries[bindingRecord(recent).key] != recent {
		t.Fatal("expiry insertion hint retained a removed entry")
	}
}

func TestStateBindingStoreExpiryMatchesScan(t *testing.T) {
	const capacity = 8
	const ttl = 12 * time.Nanosecond
	clock := &stateBindingTestClock{now: time.Unix(0, 0)}
	store := newTestStateBindingStore(t, capacity, ttl, clock.Now)
	rng := rand.New(rand.NewPCG(42, 19))
	type binding struct {
		key      stateBindingKey
		owner    stateBindingOwner
		deadline time.Time
	}
	var lru []binding
	var stats stateBindingStoreStats
	prune := func() {
		before := len(lru)
		lru = slices.DeleteFunc(lru, func(b binding) bool { return !clock.Now().Before(b.deadline) })
		stats.expirations += uint64(before - len(lru))
	}
	for step := range 10000 {
		clock.Advance(time.Duration(rng.IntN(5)-1) * time.Nanosecond)
		token := stateBindingToken{stateBindingTypeResponseID, strconv.Itoa(rng.IntN(12))}
		owner := stateBindingOwner{routeID: "route", targetID: strconv.Itoa(rng.IntN(2))}
		const (
			lookup = iota
			bind
			batch
			bootstrap
		)
		op := rng.IntN(4)
		if op == bootstrap || rng.IntN(5) == 0 {
			token.stateType = stateBindingTypeConversationID
		}
		key := store.bindingKey(token.stateType, token.value)
		before := stats.evictions
		if op == batch {
			prune()
		}
		var current binding
		if i := slices.IndexFunc(lru, func(b binding) bool { return b.key == key }); i >= 0 {
			current = lru[i]
			lru = slices.Delete(lru, i, i+1)
			if !clock.Now().Before(current.deadline) {
				stats.expirations++
				current = binding{}
			}
		}
		missing := current == (binding{})
		switch {
		case missing && op != lookup:
			if len(lru) == capacity {
				prune()
			}
			if len(lru) == capacity {
				lru = lru[1:]
				stats.evictions++
			}
			current = binding{key, owner, clock.Now().Add(ttl)}
		case (op == bind || op == batch) && current.owner.valid():
			current.deadline = clock.Now().Add(ttl)
			if current.owner != owner {
				current.owner = stateBindingOwner{}
				stats.collisions++
			}
		}
		want := stateBindingLookupResult{outcome: stateBindingLookupUnknown}
		if current != (binding{}) {
			lru = append(lru, current)
			want = stateBindingLookupResult{outcome: stateBindingLookupKnown, owner: current.owner}
			if !current.owner.valid() {
				want.outcome = stateBindingLookupConflict
			}
		}

		var got stateBindingLookupResult
		var delta uint64
		switch op {
		case lookup:
			got = store.lookup(token.stateType, token.value)
		case bind:
			got = store.bind(token.stateType, token.value, owner)
		case batch:
			got, delta = store.bindAllWithEvictionDelta([]stateBindingToken{token}, owner)
		case bootstrap:
			var created bool
			got, created, delta = store.resolveOrBindConversationForRoute(owner.routeID, token, owner)
			if created != missing {
				t.Fatalf("step %d: bootstrap = %v, want %v", step, created, missing)
			}
		}
		if got != want {
			t.Fatalf("step %d: op %d on %v got %+v, want %+v", step, op, token, got, want)
		}
		if (op == batch || op == bootstrap) && delta != stats.evictions-before {
			t.Fatalf("step %d: eviction delta %d, want %d", step, delta, stats.evictions-before)
		}
		if store.evictions != stats.evictions || store.expirations != stats.expirations || store.collisions != stats.collisions {
			t.Fatalf("step %d: evictions=%d expirations=%d collisions=%d, want %+v", step, store.evictions, store.expirations, store.collisions, stats)
		}
		if len(store.entries) != len(lru) || store.recency.Len() != len(lru) {
			t.Fatalf("step %d: entries=%d recency=%d, want %d", step, len(store.entries), store.recency.Len(), len(lru))
		}
		checkStateBindingExpiryOrder(t, store)
		elem := store.recency.Back()
		for _, b := range lru {
			r := elem.Value.(*stateBindingRecord)
			if store.entries[b.key] != elem || r.owner != b.owner || r.expiresAt != b.deadline {
				t.Fatalf("step %d: record %+v, want %+v", step, r, b)
			}
			elem = elem.Prev()
		}
	}
	clock.Advance(time.Hour)
	prune()
	if got := store.stats(); got != stats {
		t.Fatalf("after drain: got %+v, want %+v", got, stats)
	}
	checkStateBindingExpiryOrder(t, store)
}

func TestStateBindingStoreExpiryAfterConflictedBatch(t *testing.T) {
	clock := &stateBindingTestClock{now: time.Unix(0, 0)}
	store := newTestStateBindingStore(t, 3, 10*time.Second, clock.Now)
	a := stateBindingOwner{routeID: "route", targetID: "a"}
	b := stateBindingOwner{routeID: "route", targetID: "b"}
	x := stateBindingToken{stateBindingTypeResponseID, "x"}
	y := stateBindingToken{stateBindingTypeResponseID, "y"}
	z := stateBindingToken{stateBindingTypeResponseID, "z"}
	store.bind(x.stateType, x.value, a)
	store.bind(y.stateType, y.value, b)
	clock.Advance(5 * time.Second)
	batch := []stateBindingToken{x, y, z}
	requireStateBindingResult(t, store.bindAll(batch, a), stateBindingLookupConflict, stateBindingOwner{})
	clock.Advance(4 * time.Second)
	requireStateBindingResult(t, store.bindAll(batch, a), stateBindingLookupConflict, stateBindingOwner{})
	clock.Advance(time.Second)
	if got := store.stats(); got != (stateBindingStoreStats{entries: 1, tombstones: 1, collisions: 1, expirations: 1}) {
		t.Fatalf("at original deadline: %+v", got)
	}
	clock.Advance(5 * time.Second)
	requireStateBindingResult(t, store.bindAll(batch, b), stateBindingLookupKnown, b)
	if got := store.stats(); got != (stateBindingStoreStats{entries: 3, collisions: 1, expirations: 2}) {
		t.Fatalf("at collision deadline: %+v", got)
	}
}

func TestStateBindingStoreExpiryBurstAndReuse(t *testing.T) {
	const size = 256
	const ttl = time.Hour
	clock := &stateBindingTestClock{now: time.Unix(0, 0)}
	store := newTestStateBindingStore(t, size, ttl, clock.Now)
	owner := stateBindingOwner{routeID: "r", targetID: "a"}
	other := stateBindingOwner{routeID: "r", targetID: "b"}
	tokens := make([]stateBindingToken, size)
	for i := range tokens {
		tokens[i] = stateBindingToken{stateBindingTypeResponseID, strconv.Itoa(i)}
	}
	for cycle := range 3 {
		requireStateBindingResult(t, store.bindAll(tokens, owner), stateBindingLookupKnown, owner)
		clock.Advance(ttl / 2)
		requireStateBindingResult(t, store.bindAll(tokens[23:25], owner), stateBindingLookupKnown, owner)
		requireStateBindingResult(t, store.bind(stateBindingTypeResponseID, "7", other), stateBindingLookupConflict, stateBindingOwner{})
		store.lookup(stateBindingTypeResponseID, "23")
		store.lookup(stateBindingTypeResponseID, "0")
		clock.Advance(ttl / 2)
		want := stateBindingStoreStats{entries: 3, tombstones: 1, collisions: uint64(cycle + 1), expirations: uint64((cycle+1)*size - 3)}
		if got := store.stats(); got != want {
			t.Fatalf("cycle %d partial expiry: %+v, want %+v", cycle, got, want)
		}
		checkStateBindingExpiryOrder(t, store)
		if store.recency.Len() != 3 || store.recency.Back() != store.entries[store.bindingKey(stateBindingTypeResponseID, "24")] {
			t.Fatal("partial expiry lost survivor recency")
		}
		clock.Advance(ttl / 2)
		want = stateBindingStoreStats{collisions: uint64(cycle + 1), expirations: uint64((cycle + 1) * size)}
		if got := store.stats(); got != want || store.recency.Len() != 0 {
			t.Fatalf("cycle %d full expiry: %+v, want %+v", cycle, got, want)
		}
		checkStateBindingExpiryOrder(t, store)
	}
}

func TestStateBindingStoreExpiryOutOfOrderBatch(t *testing.T) {
	clock := &stateBindingTestClock{now: time.Unix(0, 0)}
	store := newTestStateBindingStore(t, 6, time.Hour, clock.Now)
	owner := stateBindingOwner{routeID: "route", targetID: "target"}
	const id = stateBindingTypeResponseID
	store.bind(id, "first", owner)
	clock.Advance(10 * time.Minute)
	store.bind(id, "last", owner)
	store.bind(id, "refresh", owner)
	clock.Advance(-5 * time.Minute)
	batch := []stateBindingToken{{id, "a"}, {id, "refresh"}, {id, "b"}}
	requireStateBindingResult(t, store.bindAll(batch, owner), stateBindingLookupKnown, owner)
	clock.Advance(-10 * time.Minute)
	store.bind(id, "earliest", owner)
	store.lookup(id, "first")
	checkStateBindingExpiryOrder(t, store)
	clock.Advance(time.Hour)
	for _, want := range []int{5, 4, 1, 0} {
		if got := store.stats(); got.entries != want || got.expirations != uint64(6-want) || got.evictions != 0 {
			t.Fatalf("at %v: %+v, want %d live", clock.Now(), got, want)
		}
		checkStateBindingExpiryOrder(t, store)
		clock.Advance(5 * time.Minute)
	}
}
