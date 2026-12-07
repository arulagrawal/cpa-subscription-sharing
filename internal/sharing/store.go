package sharing

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
)

// ErrRevisionConflict reports a write based on a stale revision.
var ErrRevisionConflict = errors.New("routing changed since it was loaded; reload and try again")

// ErrInvalidState wraps a change the routing rules reject.
var ErrInvalidState = errors.New("invalid routing")

// stateStore is the single writer of state.json. Readers take the published snapshot
// without locking; writers serialize on mu and compare revisions before replacing it.
type stateStore struct {
	path    string
	mu      sync.Mutex
	current atomic.Pointer[State]
}

func openStateStore(dir string) (*stateStore, error) {
	store := &stateStore{path: filepath.Join(dir, "state.json")}
	state := State{Keys: map[string]KeyPolicy{}}
	raw, err := os.ReadFile(store.path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal(raw, &state); err != nil {
			return nil, fmt.Errorf("decode %s: %w", store.path, err)
		}
		if err := state.Validate(); err != nil {
			return nil, fmt.Errorf("%s: %w", store.path, err)
		}
		if state.Keys == nil {
			state.Keys = map[string]KeyPolicy{}
		}
	}
	store.current.Store(&state)
	return store, nil
}

func (s *stateStore) Load() State {
	return *s.current.Load()
}

// Update applies mutate to a copy of the state at revision and persists the result.
func (s *stateStore) Update(revision int64, mutate func(*State)) (State, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.current.Load()
	if revision != current.Revision {
		return *current, ErrRevisionConflict
	}
	next := cloneState(*current)
	mutate(&next)
	if err := next.Validate(); err != nil {
		return *current, fmt.Errorf("%w: %v", ErrInvalidState, err)
	}
	next.Revision = current.Revision + 1
	if err := writeFileAtomic(s.path, next); err != nil {
		return *current, err
	}
	s.current.Store(&next)
	return next, nil
}

func cloneState(state State) State {
	out := State{Revision: state.Revision, Keys: make(map[string]KeyPolicy, len(state.Keys)), Connections: make(map[string]Limits, len(state.Connections))}
	for scope, policy := range state.Keys {
		policy.Primary = append([]string(nil), policy.Primary...)
		policy.Shared = append([]string(nil), policy.Shared...)
		out.Keys[scope] = policy
	}
	for index, limits := range state.Connections {
		out.Connections[index] = limits
	}
	return out
}

func writeFileAtomic(path string, value any) error {
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".state-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
