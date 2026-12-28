package proxy

import (
	"errors"
	"reflect"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func TestConversationHistoryIndexLookupReadsOnlyTheNewestMatch(t *testing.T) {
	bindings, history, _ := newConversationHistoryStorageFixture(t, ConversationMigrationConfig{})
	now := time.Now()
	first := conversationHistoryStorageSnapshot(history, "lookup-first", "lookup-root", now)
	second := conversationHistoryStorageSnapshot(history, "lookup-second", "lookup-root", now)
	for _, snapshot := range []*conversationSnapshot{first, second} {
		saveConversationHistoryStorageSnapshot(t, history, snapshot)
	}
	unknown := history.indexKey(first.RouteID, "unknown", "unknown")
	keys := append(append([][]byte{}, first.Indexes...), second.Indexes...)
	keys = append(keys, unknown)

	if got, err := history.lookupIndexes(keys); err != nil || !reflect.DeepEqual(got, second) {
		t.Fatalf("lookup = %+v, %v; want the newest match", got, err)
	}
	if got, err := history.lookupIndexes(append(append([][]byte{}, first.Indexes...), unknown)); err != nil || !reflect.DeepEqual(got, first) {
		t.Fatalf("lookup with a trailing unknown key = %+v, %v; want the earlier match", got, err)
	}

	corrupt := func(snapshot *conversationSnapshot) {
		t.Helper()
		if err := bindings.durable.db.Update(func(tx *bolt.Tx) error {
			snapshots := tx.Bucket(conversationSnapshotsBucket)
			key := history.responseKey(snapshot.RouteID, snapshot.ResponseID)
			value := append([]byte(nil), snapshots.Get(key)...)
			value[len(value)-1] ^= 1
			return snapshots.Put(key, value)
		}); err != nil {
			t.Fatal(err)
		}
	}
	corrupt(first)
	if got, err := history.lookupIndexes(keys); err != nil || !reflect.DeepEqual(got, second) {
		t.Fatalf("lookup past an unused earlier record = %+v, %v", got, err)
	}
	corrupt(second)
	if _, err := history.lookupIndexes(keys); !errors.Is(err, errConversationHistoryStorage) {
		t.Fatalf("lookup of a corrupt match = %v, want a storage error", err)
	}
}
