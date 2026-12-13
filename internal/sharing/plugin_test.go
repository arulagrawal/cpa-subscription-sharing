package sharing

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

var testNow = time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

// fakeHost serves host callbacks from a credential list and a canned usage response.
type fakeHost struct {
	mu          sync.Mutex
	auths       []pluginapi.HostAuthFileEntry
	apiKeys     []pluginapi.HostAuthModels
	models      map[string][]string
	usageStatus int
	usageBody   string
	calls       []string
}

func (h *fakeHost) Call(method string, payload []byte) ([]byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, method)
	var result any
	switch method {
	case "host.auth.list":
		result = map[string]any{"files": h.auths}
	case "host.auth.models":
		credentials := []pluginapi.HostAuthModels{}
		for _, auth := range h.auths {
			credentials = append(credentials, pluginapi.HostAuthModels{ID: auth.ID, AuthIndex: auth.AuthIndex, Provider: auth.Provider, Models: h.models[auth.AuthIndex]})
		}
		result = pluginapi.HostAuthModelsResponse{Credentials: append(credentials, h.apiKeys...)}
	case "host.auth.get":
		var req pluginapi.HostAuthGetRequest
		_ = json.Unmarshal(payload, &req)
		result = pluginapi.HostAuthGetResponse{AuthIndex: req.AuthIndex, JSON: json.RawMessage(`{"type":"claude","access_token":"tok-` + req.AuthIndex + `"}`)}
	case "host.http.do":
		var req struct {
			URL     string      `json:"url"`
			Headers http.Header `json:"headers"`
		}
		_ = json.Unmarshal(payload, &req)
		if req.URL != claudeUsageURL || !strings.HasPrefix(req.Headers.Get("Authorization"), "Bearer tok-") {
			return json.Marshal(map[string]any{"ok": false, "error": map[string]string{"message": "unexpected request"}})
		}
		result = pluginapi.HTTPResponse{StatusCode: h.usageStatus, Body: []byte(h.usageBody)}
	case "host.log":
		result = struct{}{}
	default:
		return nil, fmt.Errorf("unexpected host call %s", method)
	}
	raw, _ := json.Marshal(result)
	return json.Marshal(map[string]any{"ok": true, "result": json.RawMessage(raw)})
}

func (h *fakeHost) count(method string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, call := range h.calls {
		if call == method {
			n++
		}
	}
	return n
}

func claudeAuth(index string) pluginapi.HostAuthFileEntry {
	return pluginapi.HostAuthFileEntry{ID: "id-" + index, AuthIndex: index, Name: index + ".json", Provider: "claude"}
}

type harness struct {
	t      *testing.T
	host   *fakeHost
	plugin *Plugin
	dir    string
	now    time.Time
}

func newHarness(t *testing.T, configYAML string) *harness {
	t.Helper()
	h := &harness{t: t, now: testNow, dir: t.TempDir()}
	h.host = &fakeHost{
		auths:       []pluginapi.HostAuthFileEntry{claudeAuth("own"), claudeAuth("own2"), claudeAuth("lend")},
		usageStatus: 200,
	}
	h.start(configYAML)
	return h
}

// start registers a fresh plugin over the harness data directory, with the poller
// stopped so each test drives rounds itself.
func (h *harness) start(configYAML string) {
	h.t.Helper()
	h.plugin = New(h.host)
	h.plugin.now = func() time.Time { return h.now }
	h.call("plugin.register", map[string]any{"config_yaml": []byte("data_dir: " + h.dir + "\n" + configYAML)})
	h.plugin.Shutdown()
	h.t.Cleanup(h.plugin.Shutdown)
}

func (h *harness) call(method string, payload any) json.RawMessage {
	h.t.Helper()
	raw, _ := json.Marshal(payload)
	var env envelope
	if err := json.Unmarshal(h.plugin.Handle(method, raw), &env); err != nil {
		h.t.Fatalf("%s: %v", method, err)
	}
	if !env.OK {
		h.t.Fatalf("%s failed: %+v", method, env.Error)
	}
	return env.Result
}

func (h *harness) manage(method, path string, body any) (int, json.RawMessage) {
	h.t.Helper()
	req := pluginapi.ManagementRequest{Method: method, Path: path}
	if body != nil {
		req.Body, _ = json.Marshal(body)
	}
	var resp pluginapi.ManagementResponse
	if err := json.Unmarshal(h.call("management.handle", req), &resp); err != nil {
		h.t.Fatal(err)
	}
	return resp.StatusCode, resp.Body
}

func (h *harness) state() StateView {
	h.t.Helper()
	status, body := h.manage("GET", managementBase+"/state", nil)
	if status != 200 {
		h.t.Fatalf("GET /state = %d %s", status, body)
	}
	var view StateView
	if err := json.Unmarshal(body, &view); err != nil {
		h.t.Fatal(err)
	}
	return view
}

func (h *harness) setPolicy(key string, primary, shared []string) {
	h.t.Helper()
	status, body := h.manage("PUT", managementBase+"/keys/policy", map[string]any{
		"revision": h.state().Revision, "caller_scope": CallerScope(key), "label": "sk-...", "primary": primary, "shared": shared,
	})
	if status != 200 {
		h.t.Fatalf("PUT policy = %d %s", status, body)
	}
}

func (h *harness) pick(key string, metadata map[string]any, candidates ...string) pluginapi.SchedulerPickResponse {
	h.t.Helper()
	if metadata == nil {
		metadata = map[string]any{}
	}
	if key != "" {
		metadata["caller_scope"] = CallerScope(key)
	}
	req := pluginapi.SchedulerPickRequest{Provider: "claude", Options: pluginapi.SchedulerOptions{Metadata: metadata}}
	for _, id := range candidates {
		req.Candidates = append(req.Candidates, pluginapi.SchedulerAuthCandidate{ID: id, Provider: "claude"})
	}
	var resp pluginapi.SchedulerPickResponse
	if err := json.Unmarshal(h.call("scheduler.pick", req), &resp); err != nil {
		h.t.Fatal(err)
	}
	return resp
}

func (h *harness) usage(key, index, model string, at time.Time, input, output int64) {
	h.t.Helper()
	h.call("usage.handle", pluginapi.UsageRecord{
		APIKey: key, AuthIndex: index, Model: model, RequestedAt: at,
		Detail: pluginapi.UsageDetail{InputTokens: input, OutputTokens: output, TotalTokens: input + output},
	})
}

// observe stores a usage reading for index through a manual refresh.
func (h *harness) observe(index string, fiveUsed, weekUsed float64, fiveReset, weekReset time.Time) {
	h.t.Helper()
	h.host.usageBody = fmt.Sprintf(`{"five_hour":{"utilization":%v,"resets_at":%q},"seven_day":{"utilization":%v,"resets_at":%q}}`,
		fiveUsed, fiveReset.Format(time.RFC3339), weekUsed, weekReset.Format(time.RFC3339))
	if status, body := h.manage("POST", managementBase+"/quota/refresh", map[string]string{"auth_index": index}); status != 200 {
		h.t.Fatalf("refresh = %d %s", status, body)
	}
}

func assertDelegated(t *testing.T, resp pluginapi.SchedulerPickResponse, excluded ...string) {
	t.Helper()
	if resp.Handled || resp.Reject || resp.AuthID != "" || resp.DelegateBuiltin != "" || !slices.Equal(resp.ExcludeCandidates, excluded) {
		t.Fatalf("pick = %+v, want host selection excluding %v", resp, excluded)
	}
}

func assertRejected(t *testing.T, resp pluginapi.SchedulerPickResponse) {
	t.Helper()
	if !resp.Handled || !resp.Reject || resp.RejectCode != "scoped_connection_unavailable" || resp.RejectHTTPStatus != 503 {
		t.Fatalf("pick = %+v, want scoped 503 rejection", resp)
	}
}

func TestCallerScopeMatchesCPA(t *testing.T) {
	for _, key := range []string{"sk-alpha", "  sk-padded\t", "", "   ", "ключ"} {
		if got, want := CallerScope(key), session.CallerScope(key); got != want {
			t.Errorf("CallerScope(%q) = %q, CPA = %q", key, got, want)
		}
	}
}

func TestUnscopedKeysUseBuiltinScheduler(t *testing.T) {
	h := newHarness(t, "")
	if resp := h.pick("sk-free", nil, "id-own"); resp.Handled {
		t.Fatalf("no policies: %+v", resp)
	}
	h.setPolicy("sk-team", []string{"own"}, nil)
	assertDelegated(t, h.pick("sk-free", nil, "id-own", "id-lend"))
}

func TestPrimaryConnectionsUseHostRouting(t *testing.T) {
	h := newHarness(t, "")
	h.setPolicy("sk-team", []string{"own2", "own"}, nil)
	assertDelegated(t, h.pick("sk-team", nil, "id-own", "id-own2", "id-lend"), "id-lend")
	assertDelegated(t, h.pick("sk-team", nil, "id-own", "id-lend"), "id-lend")
	assertRejected(t, h.pick("sk-team", nil))
	assertRejected(t, h.pick("sk-team", nil, "id-lend"))
}

func TestFilterAcrossProviders(t *testing.T) {
	h := newHarness(t, "")
	h.setPolicy("sk-team", []string{"own", "own2"}, nil)
	for _, provider := range append(cpaProviderKeys(t), "openai-compatible-deepseek", "custom-provider") {
		t.Run(provider, func(t *testing.T) {
			for _, mixed := range []bool{false, true} {
				req := pluginapi.SchedulerPickRequest{
					Provider: provider, Providers: []string{provider}, Model: "test", Stream: mixed,
					Options: pluginapi.SchedulerOptions{Metadata: map[string]any{"caller_scope": CallerScope("sk-team")}},
					Candidates: []pluginapi.SchedulerAuthCandidate{
						{Provider: provider, ID: "id-lend", Priority: 20},
						{Provider: provider, ID: "id-own", Priority: -1},
						{Provider: provider, ID: "id-own2", Priority: 10},
					},
				}
				if mixed {
					req.Provider = "mixed"
					req.Providers = append(req.Providers, "other")
					req.Candidates[2].Provider = "other"
				}
				var resp pluginapi.SchedulerPickResponse
				if err := json.Unmarshal(h.call("scheduler.pick", req), &resp); err != nil {
					t.Fatal(err)
				}
				assertDelegated(t, resp, "id-lend")
			}
		})
	}
}

func TestUnrepresentableExclusionsFailClosed(t *testing.T) {
	h := newHarness(t, "")
	h.setPolicy("sk-team", []string{"own"}, nil)
	for _, id := range []string{"", " ", " id-lend", "id-own "} {
		assertRejected(t, h.pick("sk-team", nil, "id-own", id))
	}
}

func TestSharedConnectionJoinsPrimaryPool(t *testing.T) {
	h := newHarness(t, "")
	h.setPolicy("sk-team", []string{"own"}, []string{"lend"})
	h.setPolicy("sk-lender", []string{"lend"}, nil)
	assertRejected(t, h.pick("sk-team", nil, "id-lend"))

	h.observe("lend", 20, 10, h.now.Add(time.Hour), h.now.Add(48*time.Hour))
	assertDelegated(t, h.pick("sk-team", nil, "id-own", "id-lend"))
	assertDelegated(t, h.pick("sk-team", nil, "id-lend"))
}

func TestSharedConnectionFailsClosed(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Reading, time.Time)
	}{
		{"stale", func(r *Reading, now time.Time) { r.ObservedAt = now.Add(-15 * time.Minute).UnixMilli() }},
		{"future", func(r *Reading, now time.Time) { r.ObservedAt = now.Add(time.Second).UnixMilli() }},
		{"unobserved", func(r *Reading, _ time.Time) { r.ObservedAt = 0 }},
		{"five-hour reset passed", func(r *Reading, now time.Time) { r.FiveHourResetAt = now.UnixMilli() }},
		{"weekly reset passed", func(r *Reading, now time.Time) { r.WeeklyResetAt = now.Add(-time.Minute).UnixMilli() }},
		{"unstarted window not full", func(r *Reading, _ time.Time) { r.FiveHourResetAt, r.FiveHourRemaining = 0, 99 }},
		{"five-hour cap reached", func(r *Reading, _ time.Time) { r.OthersFiveHourUsed = 50 }},
		{"weekly cap reached", func(r *Reading, _ time.Time) { r.OthersWeeklyUsed = 25 }},
		{"NaN remaining", func(r *Reading, _ time.Time) { r.WeeklyRemaining = math.NaN() }},
		{"negative others", func(r *Reading, _ time.Time) { r.OthersWeeklyUsed = -1 }},
		{"remaining above 100", func(r *Reading, _ time.Time) { r.FiveHourRemaining = 101 }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, "")
			h.setPolicy("sk-team", []string{"own"}, []string{"lend"})
			reading := Reading{Observation: Observation{
				ObservedAt: h.now.Add(-time.Minute).UnixMilli(), FiveHourRemaining: 80, WeeklyRemaining: 90,
				FiveHourResetAt: h.now.Add(time.Hour).UnixMilli(), WeeklyResetAt: h.now.Add(48 * time.Hour).UnixMilli(),
			}, OthersFiveHourUsed: 10, OthersWeeklyUsed: 5}
			h.plugin.quota.readings.Store(&map[string]Reading{"lend": reading})
			assertDelegated(t, h.pick("sk-team", nil, "id-lend"))

			tc.mutate(&reading, h.now)
			h.plugin.quota.readings.Store(&map[string]Reading{"lend": reading})
			assertDelegated(t, h.pick("sk-team", nil, "id-own", "id-lend"), "id-lend")
			assertRejected(t, h.pick("sk-team", nil, "id-lend"))
		})
	}
}

func TestUnstartedFullWindowAllowsBorrowing(t *testing.T) {
	h := newHarness(t, "")
	h.setPolicy("sk-team", []string{"own"}, []string{"lend"})
	h.host.usageBody = `{"five_hour":{"utilization":0,"resets_at":null},"seven_day":{"utilization":0,"resets_at":null}}`
	if status, body := h.manage("POST", managementBase+"/quota/refresh", map[string]string{"auth_index": "lend"}); status != 200 {
		t.Fatalf("refresh = %d %s", status, body)
	}
	assertDelegated(t, h.pick("sk-team", nil, "id-lend"))
}

func TestPerConnectionLimits(t *testing.T) {
	h := newHarness(t, "")
	h.setPolicy("sk-team", []string{"own"}, []string{"lend"})
	h.setPolicy("sk-lender", []string{"lend"}, nil)
	h.usage("sk-team", "lend", "claude-sonnet-4-5", h.now.Add(-time.Minute), 1000, 1000)
	h.observe("lend", 40, 20, h.now.Add(time.Hour), h.now.Add(48*time.Hour))
	// Others used 40% of the five-hour window and 20% of the week: under 50/25.
	assertDelegated(t, h.pick("sk-team", nil, "id-lend"))

	status, body := h.manage("PUT", managementBase+"/connections/sharing", map[string]any{
		"revision": h.state().Revision, "auth_index": "lend", "others_five_hour": 40, "others_weekly": 25,
	})
	if status != 200 {
		t.Fatalf("PUT sharing = %d %s", status, body)
	}
	assertRejected(t, h.pick("sk-team", nil, "id-lend"))
}

func TestEmptyCallerScope(t *testing.T) {
	h := newHarness(t, "")
	if resp := h.pick("", nil, "id-own"); resp.Handled {
		t.Fatalf("no scoped keys yet: %+v", resp)
	}
	h.setPolicy("sk-team", []string{"own"}, nil)
	assertRejected(t, h.pick("", nil, "id-own"))

	h.start("fail_closed_empty_caller_scope: false\n")
	if resp := h.pick("", nil, "id-own"); resp.Handled {
		t.Fatalf("guard disabled: %+v", resp)
	}
}

func TestPinnedAuth(t *testing.T) {
	h := newHarness(t, "")
	h.setPolicy("sk-team", []string{"own", "own2"}, nil)
	assertDelegated(t, h.pick("sk-team", map[string]any{"pinned_auth_id": "id-own2"}, "id-own", "id-own2"), "id-own")
	assertRejected(t, h.pick("sk-team", map[string]any{"pinned_auth_id": "id-lend"}, "id-own", "id-lend"))
}

func TestAmbiguousAuthIndexIsSkipped(t *testing.T) {
	h := newHarness(t, "")
	h.host.auths = append(h.host.auths, pluginapi.HostAuthFileEntry{ID: "id-twin", AuthIndex: "own", Provider: "claude"})
	h.setPolicy("sk-team", []string{"own", "own2"}, nil)
	h.now = h.now.Add(authIndexTTL)
	assertDelegated(t, h.pick("sk-team", nil, "id-own", "id-twin", "id-own2"), "id-own", "id-twin")
}

func TestNewConnectionResolvesOnMiss(t *testing.T) {
	h := newHarness(t, "")
	h.setPolicy("sk-team", []string{"fresh", "own"}, nil)
	assertDelegated(t, h.pick("sk-team", nil, "id-own", "id-fresh"), "id-fresh")
	h.host.auths = append(h.host.auths, claudeAuth("fresh"))
	h.now = h.now.Add(authIndexMinRefresh)
	assertDelegated(t, h.pick("sk-team", nil, "id-own", "id-fresh"))
}

func TestOthersAttribution(t *testing.T) {
	h := newHarness(t, "")
	h.setPolicy("sk-owner", []string{"lend"}, nil)
	h.setPolicy("sk-borrower", []string{"own"}, []string{"lend"})
	fiveReset := h.now.Add(2 * time.Hour)  // window opened 3h ago
	weekReset := h.now.Add(24 * time.Hour) // window opened 6 days ago
	// In the five-hour window: owner $3 of sonnet input, borrower $1.
	h.usage("sk-owner", "lend", "claude-sonnet-4-5", h.now.Add(-time.Hour), 1_000_000, 0)
	h.usage("sk-borrower", "lend", "claude-sonnet-4-5", h.now.Add(-2*time.Hour), 0, 66_666)
	h.usage("sk-borrower", "lend", "claude-haiku-4-5", h.now.Add(-30*time.Minute), 1_000_000, 0)
	// Before the five-hour window but inside the week: borrower $4 more.
	h.usage("sk-borrower", "lend", "claude-sonnet-4-5", h.now.Add(-4*time.Hour), 0, 266_666)
	// Other connections never count.
	h.usage("sk-borrower", "own", "claude-sonnet-4-5", h.now.Add(-time.Hour), 9_000_000, 0)

	h.observe("lend", 40, 30, fiveReset, weekReset)
	quota := connection(t, h.state(), "lend").Quota
	// five-hour: borrower $2 of $5 -> 40% share of 40% used.
	if got := quota.OthersFiveHourUsed; math.Abs(got-16) > 0.01 {
		t.Errorf("others five-hour used = %v, want 16", got)
	}
	// weekly: borrower $6 of $9 -> 2/3 share of 30% used.
	if got := quota.OthersWeeklyUsed; math.Abs(got-20) > 0.01 {
		t.Errorf("others weekly used = %v, want 20", got)
	}
	if !quota.Borrowable {
		t.Error("16% and 20% are within 50% and 25%")
	}
}

func TestAttributionFallsBackToTokensWhenUnpriced(t *testing.T) {
	h := newHarness(t, "model_pricing:\n  mystery: {input: 0, output: 0}\n")
	h.setPolicy("sk-owner", []string{"lend"}, nil)
	h.usage("sk-owner", "lend", "mystery-1", h.now.Add(-time.Minute), 300, 0)
	h.usage("sk-guest", "lend", "mystery-1", h.now.Add(-time.Minute), 100, 0)
	h.observe("lend", 40, 40, h.now.Add(time.Hour), h.now.Add(time.Hour))
	if got := connection(t, h.state(), "lend").Quota.OthersFiveHourUsed; math.Abs(got-10) > 0.01 {
		t.Errorf("others used = %v, want 10 (a quarter of the tokens)", got)
	}
}

func TestPassiveHeadersUpdateQuota(t *testing.T) {
	h := newHarness(t, "")
	h.setPolicy("sk-team", []string{"own"}, []string{"lend"})
	headers := http.Header{}
	headers.Set("Anthropic-Ratelimit-Unified-5h-Utilization", "0.25")
	headers.Set("Anthropic-Ratelimit-Unified-5h-Reset", fmt.Sprint(h.now.Add(time.Hour).Unix()))
	headers.Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.1")
	headers.Set("Anthropic-Ratelimit-Unified-7d-Reset", fmt.Sprint(h.now.Add(72*time.Hour).Unix()))
	h.call("usage.handle", pluginapi.UsageRecord{APIKey: "sk-lender", AuthIndex: "lend", Model: "claude-sonnet-4-5", RequestedAt: h.now, ResponseHeaders: headers})
	h.plugin.pollRound(t.Context())
	quota := connection(t, h.state(), "lend").Quota
	if quota == nil || quota.FiveHourRemaining != 75 || quota.WeeklyRemaining != 90 {
		t.Fatalf("quota = %+v", quota)
	}
	assertDelegated(t, h.pick("sk-team", nil, "id-lend"))
}

func TestPollerRefreshCadence(t *testing.T) {
	h := newHarness(t, "")
	h.setPolicy("sk-team", []string{"own"}, []string{"lend"})
	h.host.usageBody = fmt.Sprintf(`{"five_hour":{"utilization":10,"resets_at":%q},"seven_day":{"utilization":10,"resets_at":%q}}`,
		h.now.Add(30*time.Minute).Format(time.RFC3339), h.now.Add(72*time.Hour).Format(time.RFC3339))
	reads := func() int { return h.host.count("host.http.do") }

	h.plugin.pollRound(t.Context())
	if reads() != 1 {
		t.Fatalf("first round reads = %d, want only the shared connection", reads())
	}
	h.now = h.now.Add(4 * time.Minute)
	h.plugin.pollRound(t.Context())
	if reads() != 1 {
		t.Fatal("read again before the interval")
	}
	h.now = h.now.Add(time.Minute)
	h.plugin.pollRound(t.Context())
	if reads() != 2 {
		t.Fatal("did not read after the interval")
	}
	// A failing read is retried after the one-minute cooldown, not every round.
	h.host.usageStatus = 500
	h.now = h.now.Add(5 * time.Minute)
	h.plugin.pollRound(t.Context())
	h.plugin.pollRound(t.Context())
	if reads() != 3 {
		t.Fatalf("reads = %d, want a single failed attempt", reads())
	}
	h.now = h.now.Add(time.Minute)
	h.plugin.pollRound(t.Context())
	if reads() != 4 {
		t.Fatal("did not retry after the cooldown")
	}
}

func TestRefreshDueAfterWindowReset(t *testing.T) {
	obs := Observation{ObservedAt: testNow.UnixMilli(), FiveHourResetAt: testNow.Add(2 * time.Minute).UnixMilli()}
	if refreshDue(obs, testNow.UnixMilli(), testNow.Add(90*time.Second).UnixMilli(), 5*time.Minute) {
		t.Error("due before the reset")
	}
	if !refreshDue(obs, testNow.UnixMilli(), testNow.Add(2*time.Minute).UnixMilli(), 5*time.Minute) {
		t.Error("not due once the window reset")
	}
}

func TestStateAndUsageSurviveRestart(t *testing.T) {
	h := newHarness(t, "")
	h.setPolicy("sk-team", []string{"own"}, []string{"lend"})
	h.usage("sk-team", "lend", "claude-sonnet-4-5", h.now.Add(-time.Hour), 10, 20)
	h.usage("sk-team", "own", "claude-sonnet-4-5", h.now.Add(-9*24*time.Hour), 10, 20)
	h.start("")
	view := h.state()
	if _, ok := view.Keys[CallerScope("sk-team")]; !ok || view.Revision != 1 {
		t.Fatalf("policy lost across restart: %+v", view)
	}
	usage := view.Usage[CallerScope("sk-team")]
	if usage != (KeyUsage{Requests: 1, Tokens: 30, BorrowedRequests: 1, BorrowedTokens: 30}) {
		t.Fatalf("usage = %+v, want the recent borrowed request only", usage)
	}
}

func TestNoRawKeysPersisted(t *testing.T) {
	h := newHarness(t, "")
	h.setPolicy("sk-secret-team-key", []string{"own"}, nil)
	h.usage("sk-secret-team-key", "own", "claude-sonnet-4-5", h.now, 1, 1)
	assertNoSecret(t, h.dir, "sk-secret-team-key")
}

func connection(t *testing.T, view StateView, index string) ConnectionView {
	t.Helper()
	for _, c := range view.Connections {
		if c.AuthIndex == index {
			return c
		}
	}
	t.Fatalf("connection %s missing", index)
	return ConnectionView{}
}

func TestPricingMatchesLongestModelFamily(t *testing.T) {
	p := newPricing(map[string]Price{"claude-sonnet-4-6": {Input: 9}})
	for model, want := range map[string]float64{
		"claude-opus-5-5":          4,
		"claude-opus-5":            5,
		"claude-opus-4-20250514":   15,
		"claude-opus-4-5-20251101": 5,
		"claude-fable-5-2":         8,
		"claude-fable-5-1":         10,
		"claude-sonnet-5-5":        2,
		"claude-sonnet-4-6":        9,
		"claude-haiku-5-5":         0.1,
		"claude-haiku-4-5":         1,
		"gpt-5-codex":              1.25,
		"unknown-model":            fallbackPrice.Input,
	} {
		if got := p.price(model).Input; got != want {
			t.Errorf("%s input = %v, want %v", model, got, want)
		}
	}
}

func TestAPIKeyConnectionsRouteButNeverShare(t *testing.T) {
	h := newHarness(t, "")
	h.host.apiKeys = []pluginapi.HostAuthModels{
		{ID: "claude:apikey:ea2edd563901", AuthIndex: "ck", Provider: "claude"},
		{ID: "openai-compatibility:openrouter:d1d6b4340e6e", AuthIndex: "or", Provider: "openai-compatible-openrouter"},
	}
	view := h.state()
	for index, label := range map[string]string{"ck": "API key ea2edd56", "or": "openrouter"} {
		c := connection(t, view, index)
		if c.Kind != "api_key" || c.Label != label || c.CanShare {
			t.Errorf("%s = kind %q label %q can_share %v", index, c.Kind, c.Label, c.CanShare)
		}
	}
	if c := connection(t, view, "own"); c.Kind != "oauth" {
		t.Errorf("oauth connection kind = %q", c.Kind)
	}
	h.setPolicy("sk-team", []string{"or", "ck"}, nil)
	assertDelegated(t, h.pick("sk-team", nil, "id-own", "claude:apikey:ea2edd563901", "openai-compatibility:openrouter:d1d6b4340e6e"), "id-own")
	assertDelegated(t, h.pick("sk-team", nil, "id-own", "claude:apikey:ea2edd563901"), "id-own")
	assertRejected(t, h.pick("sk-team", nil, "id-own"))
	if status, _ := h.manage("POST", managementBase+"/quota/refresh", map[string]string{"auth_index": "ck"}); status != 400 {
		t.Errorf("quota refresh on an API key = %d, want 400", status)
	}
}

func TestModelListShowsOnlyAScopedKeysConnections(t *testing.T) {
	h := newHarness(t, "")
	h.host.models = map[string][]string{"own": {"claude-sonnet-5-5"}}
	h.host.apiKeys = []pluginapi.HostAuthModels{
		{ID: "openai-compatibility:kedaya:1", AuthIndex: "ke", Provider: "openai-compatible-kedaya", Models: []string{"gpt-6-sol", "codex-auto-review"}},
		{ID: "openai-compatibility:other:2", AuthIndex: "ot", Provider: "openai-compatible-other", Models: []string{"deepseek-v4"}},
	}
	h.setPolicy("sk-team", []string{"ke"}, nil)
	list := func(key, kind string) string {
		body := `{"object":"list","data":[{"id":"claude-sonnet-5-5"},{"id":"gpt-6-sol"},{"id":"codex-auto-review"},{"id":"deepseek-v4"}]}`
		meta := map[string]any{}
		if key != "" {
			meta[callerScopeKey] = CallerScope(key)
		}
		req, _ := json.Marshal(pluginapi.ResponseInterceptRequest{Kind: kind, Body: []byte(body), Metadata: meta})
		raw, err := h.plugin.handle("response.intercept_after", req)
		if err != nil {
			t.Fatal(err)
		}
		var env envelope
		var resp pluginapi.ResponseInterceptResponse
		if json.Unmarshal(raw, &env) != nil || json.Unmarshal(env.Result, &resp) != nil {
			t.Fatalf("bad envelope %s", raw)
		}
		return string(resp.Body)
	}
	if got, want := list("sk-team", pluginapi.ResponseInterceptKindModelList), `{"data":[{"id":"gpt-6-sol"},{"id":"codex-auto-review"}],"object":"list"}`; got != want {
		t.Errorf("scoped key sees %s, want %s", got, want)
	}
	if got := list("sk-free", pluginapi.ResponseInterceptKindModelList); got != "" {
		t.Errorf("unscoped key list changed: %s", got)
	}
	if got := list("sk-team", pluginapi.ResponseInterceptKindExecution); got != "" {
		t.Errorf("execution response changed: %s", got)
	}
}
