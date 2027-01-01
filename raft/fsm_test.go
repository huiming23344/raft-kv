package raft

import (
	"bytes"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/huiming23344/kv-raft/cmd"
	kvsError "github.com/huiming23344/kv-raft/errors"
)

type memDB struct {
	mu   sync.RWMutex
	data map[string]string
}

func newMemDB() *memDB {
	return &memDB{data: make(map[string]string)}
}

func (m *memDB) Set(key, value string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[key] = value
	return nil
}

func (m *memDB) Get(key string) (string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	v, ok := m.data[key]
	if !ok {
		return "", kvsError.KeyNotFound
	}
	return v, nil
}

func (m *memDB) Remove(key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.data[key]; !ok {
		return kvsError.KeyNotFound
	}
	delete(m.data, key)
	return nil
}

type bufSink struct {
	bytes.Buffer
	canceled bool
	closed   bool
}

func (b *bufSink) ID() string    { return "test-snap" }
func (b *bufSink) Cancel() error { b.canceled = true; return nil }
func (b *bufSink) Close() error  { b.closed = true; return nil }

func encodeCommand(t *testing.T, c cmd.Command) []byte {
	t.Helper()
	b, err := c.IntoFrame().Bytes()
	if err != nil {
		t.Fatalf("failed to encode command: %v", err)
	}
	return b
}

func TestFSMSnapshotAndRestore(t *testing.T) {
	srcDB := newMemDB()
	fsm := NewFSM(srcDB)

	fsm.Apply(&raft.Log{Index: 1, Term: 1, Data: encodeCommand(t, cmd.NewSet("k1", "v1"))})
	fsm.Apply(&raft.Log{Index: 2, Term: 1, Data: encodeCommand(t, cmd.NewSet("k2", "v2"))})
	fsm.Apply(&raft.Log{Index: 3, Term: 1, Data: encodeCommand(t, cmd.NewDelete("k1"))})

	snap, err := fsm.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot() returned error: %v", err)
	}
	if snap == nil {
		t.Fatalf("Snapshot() returned nil FSMSnapshot")
	}

	sink := &bufSink{}
	if err := snap.Persist(sink); err != nil {
		t.Fatalf("Persist() returned error: %v", err)
	}
	snap.Release()

	dstDB := newMemDB()
	dstFSM := NewFSM(dstDB)
	dstFSM.Apply(&raft.Log{Index: 1, Term: 1, Data: encodeCommand(t, cmd.NewSet("stale", "old"))})

	if err := dstFSM.Restore(io.NopCloser(bytes.NewReader(sink.Bytes()))); err != nil {
		t.Fatalf("Restore() returned error: %v", err)
	}

	if got, err := dstDB.Get("k2"); err != nil || got != "v2" {
		t.Fatalf("Get(k2) = (%q, %v), want (%q, nil)", got, err, "v2")
	}
	if _, err := dstDB.Get("k1"); !errors.Is(err, kvsError.KeyNotFound) {
		t.Fatalf("Get(k1) err = %v, want KeyNotFound", err)
	}
	if _, err := dstDB.Get("stale"); !errors.Is(err, kvsError.KeyNotFound) {
		t.Fatalf("Get(stale) err = %v, want KeyNotFound", err)
	}
}

func TestRaftTakeSnapshotDoesNotPanic(t *testing.T) {
	cfg := raft.DefaultConfig()
	cfg.LocalID = raft.ServerID("node-1")
	cfg.HeartbeatTimeout = 50 * time.Millisecond
	cfg.ElectionTimeout = 50 * time.Millisecond
	cfg.LeaderLeaseTimeout = 50 * time.Millisecond
	cfg.CommitTimeout = 10 * time.Millisecond

	_, trans := raft.NewInmemTransport(raft.ServerAddress("node-1"))
	store := raft.NewInmemStore()
	snapStore := raft.NewInmemSnapshotStore()
	fsm := NewFSM(newMemDB())

	r, err := raft.NewRaft(cfg, fsm, store, store, snapStore, trans)
	if err != nil {
		t.Fatalf("NewRaft error: %v", err)
	}
	defer r.Shutdown()

	f := r.BootstrapCluster(raft.Configuration{
		Servers: []raft.Server{{ID: cfg.LocalID, Address: trans.LocalAddr()}},
	})
	if err := f.Error(); err != nil {
		t.Fatalf("BootstrapCluster error: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for r.State() != raft.Leader && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if r.State() != raft.Leader {
		t.Fatalf("node did not become leader")
	}

	if err := r.Apply(encodeCommand(t, cmd.NewSet("foo", "bar")), time.Second).Error(); err != nil {
		t.Fatalf("Apply error: %v", err)
	}
	if err := r.Snapshot().Error(); err != nil {
		t.Fatalf("Snapshot() error: %v", err)
	}
}
