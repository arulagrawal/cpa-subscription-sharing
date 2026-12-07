package sharing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	authIndexTTL        = 30 * time.Second
	authIndexMinRefresh = 2 * time.Second
	pollTick            = time.Minute
	// pollRoundLimit bounds credential-bearing reads per tick, as OMC's auto refresh does.
	pollRoundLimit = 16
	claudeUsageURL = "https://api.anthropic.com/api/oauth/usage"
)

// authIndex maps auth_index to auth ID from host.auth.list, refreshed on TTL or on a
// lookup miss. An index two credentials claim maps to "" so neither is chosen.
type authIndex struct {
	mu        sync.Mutex
	ids       map[string]string
	entries   []pluginapi.HostAuthFileEntry
	refreshed time.Time
}

func (a *authIndex) store(entries []pluginapi.HostAuthFileEntry, now time.Time) {
	ids := make(map[string]string, len(entries))
	for _, entry := range entries {
		index := strings.TrimSpace(entry.AuthIndex)
		if index == "" {
			continue
		}
		if _, claimed := ids[index]; claimed {
			ids[index] = ""
			continue
		}
		ids[index] = entry.ID
	}
	a.ids, a.entries, a.refreshed = ids, entries, now
}

// Resolve returns the index map, refreshing it first when it is stale or lacks one of
// the wanted indexes. A failed refresh keeps the previous map.
func (a *authIndex) Resolve(p *Plugin, want []string) map[string]string {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := p.now()
	missing := false
	for _, index := range want {
		if _, ok := a.ids[index]; !ok {
			missing = true
			break
		}
	}
	age := now.Sub(a.refreshed)
	if age >= authIndexTTL || (missing && age >= authIndexMinRefresh) {
		if entries, err := p.listAuths(); err == nil {
			a.store(entries, now)
		}
	}
	return a.ids
}

// Entries refreshes and returns the host's credential list.
func (a *authIndex) Entries(p *Plugin) ([]pluginapi.HostAuthFileEntry, error) {
	entries, err := p.listAuths()
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	a.store(entries, p.now())
	a.mu.Unlock()
	return entries, nil
}

// quotaBook holds raw observations and the attributed readings scheduler.pick reads.
type quotaBook struct {
	mu           sync.Mutex
	observations map[string]Observation
	attempts     map[string]int64
	lastErrors   map[string]string
	readings     atomic.Pointer[map[string]Reading]
}

func (q *quotaBook) Readings() map[string]Reading {
	if readings := q.readings.Load(); readings != nil {
		return *readings
	}
	return nil
}

// Observe keeps the newest observation for a connection.
func (q *quotaBook) Observe(index string, obs Observation) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.observations == nil {
		q.observations = make(map[string]Observation)
	}
	if obs.ObservedAt >= q.observations[index].ObservedAt {
		q.observations[index] = obs
	}
}

func (q *quotaBook) recordAttempt(index string, nowMS int64, err error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.attempts == nil {
		q.attempts, q.lastErrors = make(map[string]int64), make(map[string]string)
	}
	q.attempts[index] = nowMS
	if err != nil {
		q.lastErrors[index] = err.Error()
	} else {
		delete(q.lastErrors, index)
	}
}

func (q *quotaBook) snapshot() (map[string]Observation, map[string]int64, map[string]string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	observations := make(map[string]Observation, len(q.observations))
	for index, obs := range q.observations {
		observations[index] = obs
	}
	attempts := make(map[string]int64, len(q.attempts))
	for index, at := range q.attempts {
		attempts[index] = at
	}
	lastErrors := make(map[string]string, len(q.lastErrors))
	for index, message := range q.lastErrors {
		lastErrors[index] = message
	}
	return observations, attempts, lastErrors
}

// publish attributes every connection's latest observation and installs the
// result as one immutable snapshot.
func (p *Plugin) publish() {
	s := p.stores.Load()
	state := s.state.Load()
	observations, _, _ := p.quota.snapshot()
	readings := make(map[string]Reading, len(observations))
	for index, obs := range observations {
		owners := state.Owners(index)
		readings[index] = attribute(obs, func(fromMS int64) float64 {
			return s.usage.OthersShare(index, owners, fromMS)
		})
	}
	p.quota.readings.Store(&readings)
}

func (p *Plugin) poll(ctx context.Context, stopped chan struct{}) {
	defer close(stopped)
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			p.pollRound(ctx)
			timer.Reset(pollTick)
		}
	}
}

func shareable(entry pluginapi.HostAuthFileEntry) bool {
	provider := strings.ToLower(strings.TrimSpace(entry.Provider))
	if provider == "" {
		provider = strings.ToLower(strings.TrimSpace(entry.Type))
	}
	return provider == "claude" && !entry.RuntimeOnly && entry.Source != apiKeySource
}

// pollRound reads every due shared connection, then republishes attributed readings.
func (p *Plugin) pollRound(ctx context.Context) {
	s := p.stores.Load()
	s.usage.Prune(p.now())
	shared := s.state.Load().SharedIndexes()
	if len(shared) > 0 {
		entries, err := p.auths.Entries(p)
		if err != nil {
			p.logf("warn", "list credentials: %v", err)
		}
		observations, attempts, _ := p.quota.snapshot()
		cfg := p.config()
		reads := 0
		for _, entry := range entries {
			if ctx.Err() != nil || reads >= pollRoundLimit {
				break
			}
			index := entry.AuthIndex
			nowMS := p.now().UnixMilli()
			if !shared[index] || !shareable(entry) || entry.Disabled ||
				!refreshDue(observations[index], attempts[index], nowMS, cfg.refreshInterval()) {
				continue
			}
			reads++
			if err := p.refreshQuota(index); err != nil {
				p.logf("warn", "quota read for %s: %v", index, err)
			}
		}
	}
	p.publish()
}

// refreshQuota reads one Claude connection's usage windows through the host.
func (p *Plugin) refreshQuota(index string) error {
	nowMS := p.now().UnixMilli()
	obs, err := p.fetchClaudeUsage(index, nowMS)
	p.quota.recordAttempt(index, nowMS, err)
	if err != nil {
		return err
	}
	p.quota.Observe(index, obs)
	return nil
}

func (p *Plugin) fetchClaudeUsage(index string, nowMS int64) (Observation, error) {
	credential, err := callHost[pluginapi.HostAuthGetResponse](p.host, pluginabi.MethodHostAuthGet, pluginapi.HostAuthGetRequest{AuthIndex: index})
	if err != nil {
		return Observation{}, err
	}
	var token struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(credential.JSON, &token); err != nil || strings.TrimSpace(token.AccessToken) == "" {
		return Observation{}, errors.New("credential has no access token")
	}
	resp, err := callHost[pluginapi.HTTPResponse](p.host, pluginabi.MethodHostHTTPDo, map[string]any{
		"method": http.MethodGet,
		"url":    claudeUsageURL,
		"headers": http.Header{
			"Authorization":  {"Bearer " + strings.TrimSpace(token.AccessToken)},
			"Accept":         {"application/json"},
			"Content-Type":   {"application/json"},
			"Anthropic-Beta": {"oauth-2025-04-20"},
		},
	})
	if err != nil {
		return Observation{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Observation{}, fmt.Errorf("claude usage returned HTTP %d", resp.StatusCode)
	}
	return parseClaudeUsage(resp.Body, nowMS)
}
