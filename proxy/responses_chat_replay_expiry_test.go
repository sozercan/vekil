package proxy

import (
	"encoding/json"
	"testing"
	"time"
)

func TestResponsesChatReplayExpiryAfterClockRollbackAndTouches(t *testing.T) {
	base := time.Unix(0, 0)
	now := base.Add(10 * time.Minute)
	store := newResponsesChatReplayStoreWithOptions(responsesChatReplayStoreOptions{
		Now: func() time.Time { return now },
	})
	defer func() { _ = store.Close() }()
	request := newResponsesChatReplayTestRequest("expiry", replayTestCallSpec{upstreamID: "call_clock", name: "clock", visible: `{}`})
	publish := func() responsesChatReplayPublished {
		t.Helper()
		published, err := store.Publish(request)
		if err != nil {
			t.Fatal(err)
		}
		return published
	}
	middle := publish()
	now = base
	early := publish()
	now = base.Add(20 * time.Minute)
	late := publish()

	now = base.Add(time.Hour - time.Nanosecond)
	ids := []string{early.Projection.Calls[0].ID}
	early.Projection.Content = json.RawMessage(`"updated"`)
	if err := store.UpdateAssistantContent(ids, early.Projection.Content); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Resolve(request.Route, early.Projection); err != nil {
		t.Fatal(err)
	}
	now = base.Add(time.Hour)
	assertResponsesChatReplayMissing(t, store.UpdateAssistantContent(ids, early.Projection.Content))
	if stats := store.Stats(); stats.Groups != 2 || stats.Calls != 2 || stats.TotalBytes != middle.ByteSize+late.ByteSize {
		t.Fatalf("stats after first expiry = %+v", stats)
	}
	now = middle.CreatedAt.Add(time.Hour)
	if stats := store.Stats(); stats.Groups != 1 || stats.Calls != 1 || stats.TotalBytes != late.ByteSize {
		t.Fatalf("stats after second expiry = %+v", stats)
	}
	if _, err := store.Resolve(request.Route, late.Projection); err != nil {
		t.Fatal(err)
	}
}

func TestResponsesChatReplayExpiryAfterEarliestEviction(t *testing.T) {
	base := time.Unix(0, 0)
	now := base
	store := newResponsesChatReplayStoreWithOptions(responsesChatReplayStoreOptions{
		Now:       func() time.Time { return now },
		MaxGroups: 2,
	})
	defer func() { _ = store.Close() }()
	request := newResponsesChatReplayTestRequest("evict", replayTestCallSpec{upstreamID: "call_evict", name: "clock", visible: `{}`})
	for i := range 3 {
		now = base.Add(time.Duration(i) * time.Minute)
		if _, err := store.Publish(request); err != nil {
			t.Fatal(err)
		}
	}
	for i, want := range []int{2, 1, 0} {
		now = base.Add(time.Hour + time.Duration(i)*time.Minute)
		if stats := store.Stats(); stats.Groups != want || stats.Calls != want {
			t.Fatalf("stats at %v = %+v, want %d groups and calls", now, stats, want)
		}
	}
}
