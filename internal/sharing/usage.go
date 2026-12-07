package sharing

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

const usageRetention = 8 * 24 * time.Hour

// usageEvent is one attributed request. Scope is a caller_scope digest, never a key.
type usageEvent struct {
	At        int64   `json:"t"`
	Scope     string  `json:"s,omitempty"`
	AuthIndex string  `json:"i"`
	Model     string  `json:"m,omitempty"`
	Requests  int64   `json:"r"`
	Tokens    int64   `json:"k"`
	Cost      float64 `json:"c"`
}

// usageStore keeps the last eight days in memory, ordered by time, and appends each
// event to a per-day JSONL file so 5-hour and 7-day windows survive restarts.
type usageStore struct {
	dir    string
	mu     sync.Mutex
	events []usageEvent
}

func usageFileName(at int64) string {
	return "usage-" + time.UnixMilli(at).UTC().Format("20060102") + ".jsonl"
}

func openUsageStore(dir string, now time.Time) (*usageStore, error) {
	store := &usageStore{dir: dir}
	cutoff := now.Add(-usageRetention).UnixMilli()
	files, err := filepath.Glob(filepath.Join(dir, "usage-*.jsonl"))
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	for _, file := range files {
		if filepath.Base(file) < usageFileName(cutoff) {
			os.Remove(file)
			continue
		}
		if err := store.load(file, cutoff); err != nil {
			return nil, err
		}
	}
	sort.SliceStable(store.events, func(i, j int) bool { return store.events[i].At < store.events[j].At })
	return store, nil
}

func (s *usageStore) load(file string, cutoff int64) error {
	handle, err := os.Open(file)
	if err != nil {
		return err
	}
	defer handle.Close()
	scanner := bufio.NewScanner(handle)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		var event usageEvent
		// A line torn by a crash mid-append is skipped rather than failing the load.
		if json.Unmarshal(scanner.Bytes(), &event) != nil || event.At < cutoff {
			continue
		}
		s.events = append(s.events, event)
	}
	return scanner.Err()
}

func (s *usageStore) Append(event usageEvent) error {
	raw, err := json.Marshal(event)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	index := sort.Search(len(s.events), func(i int) bool { return s.events[i].At > event.At })
	s.events = append(s.events, usageEvent{})
	copy(s.events[index+1:], s.events[index:])
	s.events[index] = event
	handle, err := os.OpenFile(filepath.Join(s.dir, usageFileName(event.At)), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer handle.Close()
	_, err = handle.Write(append(raw, '\n'))
	return err
}

// Prune drops events and day files older than the retention window.
func (s *usageStore) Prune(now time.Time) {
	cutoff := now.Add(-usageRetention).UnixMilli()
	s.mu.Lock()
	keep := sort.Search(len(s.events), func(i int) bool { return s.events[i].At >= cutoff })
	s.events = append([]usageEvent(nil), s.events[keep:]...)
	s.mu.Unlock()
	files, _ := filepath.Glob(filepath.Join(s.dir, "usage-*.jsonl"))
	for _, file := range files {
		if filepath.Base(file) < usageFileName(cutoff) {
			os.Remove(file)
		}
	}
}

// since calls visit for every event at or after fromMS.
func (s *usageStore) since(fromMS int64, visit func(usageEvent)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	start := sort.Search(len(s.events), func(i int) bool { return s.events[i].At >= fromMS })
	for _, event := range s.events[start:] {
		visit(event)
	}
}

// OthersShare is the fraction of a connection's traffic since fromMS that did not
// come from its owners, weighted by cost, or by tokens when nothing was priced.
func (s *usageStore) OthersShare(authIndex string, owners map[string]bool, fromMS int64) float64 {
	var cost, tokens, ownerCost, ownerTokens float64
	s.since(fromMS, func(event usageEvent) {
		if event.AuthIndex != authIndex {
			return
		}
		cost += event.Cost
		tokens += float64(event.Tokens)
		if owners[event.Scope] {
			ownerCost += event.Cost
			ownerTokens += float64(event.Tokens)
		}
	})
	total, owned := cost, ownerCost
	if total <= 0 {
		total, owned = tokens, ownerTokens
	}
	if total <= 0 {
		return 0
	}
	return 1 - owned/total
}

// KeyUsage is one caller scope's traffic, with the part served by borrowed connections.
type KeyUsage struct {
	Requests         int64 `json:"requests"`
	Tokens           int64 `json:"tokens"`
	BorrowedRequests int64 `json:"borrowed_requests"`
	BorrowedTokens   int64 `json:"borrowed_tokens"`
}

// KeyUsages totals traffic since fromMS per caller scope. A request is borrowed when it
// was served by a connection in that key's shared list.
func (s *usageStore) KeyUsages(state State, fromMS int64) map[string]KeyUsage {
	usages := make(map[string]KeyUsage)
	s.since(fromMS, func(event usageEvent) {
		if event.Scope == "" {
			return
		}
		usage := usages[event.Scope]
		usage.Requests += event.Requests
		usage.Tokens += event.Tokens
		for _, index := range state.Keys[event.Scope].Shared {
			if index == event.AuthIndex {
				usage.BorrowedRequests += event.Requests
				usage.BorrowedTokens += event.Tokens
				break
			}
		}
		usages[event.Scope] = usage
	})
	return usages
}
