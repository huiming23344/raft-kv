package raft

import (
	"encoding/json"
	"errors"
	"io"
	"sync"

	"github.com/hashicorp/raft"
	"github.com/huiming23344/kv-raft/cmd"
	dbs "github.com/huiming23344/kv-raft/db"
	kvsError "github.com/huiming23344/kv-raft/errors"
	"github.com/huiming23344/kv-raft/network"
)

type FSM struct {
	mu    sync.RWMutex
	db    dbs.DB
	state map[string]string
}

func NewFSM(db dbs.DB) raft.FSM {
	return &FSM{
		db:    db,
		state: make(map[string]string),
	}
}

func (f *FSM) Apply(logEntry *raft.Log) interface{} {
	frame, err := network.ParseRESP(logEntry.Data)
	if err != nil {
		return &network.Frame{
			Ftype: network.Error,
			Value: err.Error(),
		}
	}
	command, err := cmd.FromFrame(frame)
	if err != nil {
		return &network.Frame{
			Ftype: network.Error,
			Value: err.Error(),
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.state == nil {
		f.state = make(map[string]string)
	}

	rsp := command.Apply(f.db)
	if rsp != nil && rsp.Ftype != network.Error {
		switch c := command.(type) {
		case *cmd.Set:
			f.state[c.Key()] = c.Value()
		case *cmd.Delete:
			delete(f.state, c.Key())
		}
	}
	return rsp
}

func (f *FSM) Snapshot() (raft.FSMSnapshot, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()

	clone := make(map[string]string, len(f.state))
	for k, v := range f.state {
		clone[k] = v
	}
	return &fsmSnapshot{data: clone}, nil
}

func (f *FSM) Restore(rc io.ReadCloser) error {
	defer rc.Close()

	restored := make(map[string]string)
	if err := json.NewDecoder(rc).Decode(&restored); err != nil {
		if !errors.Is(err, io.EOF) {
			return err
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	for k := range f.state {
		if _, ok := restored[k]; !ok {
			if err := f.db.Remove(k); err != nil && !errors.Is(err, kvsError.KeyNotFound) {
				return err
			}
		}
	}
	for k, v := range restored {
		if err := f.db.Set(k, v); err != nil {
			return err
		}
	}
	f.state = restored
	return nil
}

type fsmSnapshot struct {
	data map[string]string
}

func (s *fsmSnapshot) Persist(sink raft.SnapshotSink) error {
	encoded, err := json.Marshal(s.data)
	if err != nil {
		_ = sink.Cancel()
		return err
	}
	if _, err := sink.Write(encoded); err != nil {
		_ = sink.Cancel()
		return err
	}
	return sink.Close()
}

func (s *fsmSnapshot) Release() {}
