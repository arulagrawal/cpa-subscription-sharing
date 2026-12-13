// Package sharing implements the cpa-subscription-sharing plugin behind a raw RPC
// boundary, so everything except the cgo shell runs under plain Go tests.
package sharing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

const PluginID = "cpa-subscription-sharing"

// Version is stamped by the release build.
var Version = "0.2.0"

// Host carries one plugin-to-host callback and returns the host's raw RPC envelope.
type Host interface {
	Call(method string, payload []byte) ([]byte, error)
}

// Config is the plugin's block under plugins.configs.cpa-subscription-sharing.
type Config struct {
	FailClosedEmptyCallerScope  bool             `yaml:"fail_closed_empty_caller_scope"`
	QuotaRefreshIntervalMinutes int              `yaml:"quota_refresh_interval_minutes"`
	QuotaMaxAgeMinutes          int              `yaml:"quota_max_age_minutes"`
	DataDir                     string           `yaml:"data_dir"`
	ModelPricing                map[string]Price `yaml:"model_pricing"`
}

func defaultDataDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(os.TempDir(), PluginID)
	}
	return filepath.Join(home, ".cli-proxy-api", "plugin-data", PluginID)
}

func parseConfig(raw []byte) (Config, error) {
	cfg := Config{FailClosedEmptyCallerScope: true, QuotaRefreshIntervalMinutes: 5, QuotaMaxAgeMinutes: 15}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return Config{}, fmt.Errorf("decode plugin config: %w", err)
	}
	if cfg.QuotaRefreshIntervalMinutes < 1 || cfg.QuotaMaxAgeMinutes < 1 {
		return Config{}, errors.New("quota_refresh_interval_minutes and quota_max_age_minutes must be at least 1")
	}
	cfg.DataDir = strings.TrimSpace(cfg.DataDir)
	if cfg.DataDir == "" {
		cfg.DataDir = defaultDataDir()
	}
	return cfg, nil
}

func (c Config) refreshInterval() time.Duration {
	return time.Duration(c.QuotaRefreshIntervalMinutes) * time.Minute
}

func (c Config) maxAge() time.Duration { return time.Duration(c.QuotaMaxAgeMinutes) * time.Minute }

// Plugin is the whole plugin. Its methods are safe for concurrent RPC calls.
type Plugin struct {
	host Host
	now  func() time.Time

	lifecycle sync.Mutex
	stores    atomic.Pointer[stores]
	cfg       atomic.Pointer[Config]
	pricing   atomic.Pointer[pricing]
	stop      context.CancelFunc
	stopped   chan struct{}

	auths authIndex
	quota quotaBook
}

// stores are opened together from one data_dir.
type stores struct {
	dir   string
	state *stateStore
	usage *usageStore
}

func New(host Host) *Plugin {
	return &Plugin{host: host, now: time.Now}
}

func (p *Plugin) config() Config { return *p.cfg.Load() }

// configure applies config_yaml, reopening stores when data_dir changes, and starts the
// quota poller once. It is idempotent across plugin.register and plugin.reconfigure.
func (p *Plugin) configure(raw []byte) error {
	var req struct {
		ConfigYAML []byte `json:"config_yaml"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &req); err != nil {
			return err
		}
	}
	cfg, err := parseConfig(req.ConfigYAML)
	if err != nil {
		return err
	}
	p.lifecycle.Lock()
	defer p.lifecycle.Unlock()
	if current := p.stores.Load(); current == nil || current.dir != cfg.DataDir {
		if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
			return err
		}
		state, err := openStateStore(cfg.DataDir)
		if err != nil {
			return err
		}
		usage, err := openUsageStore(cfg.DataDir, p.now())
		if err != nil {
			return err
		}
		p.stores.Store(&stores{dir: cfg.DataDir, state: state, usage: usage})
	}
	price := newPricing(cfg.ModelPricing)
	p.pricing.Store(&price)
	p.cfg.Store(&cfg)
	if p.stop == nil {
		ctx, cancel := context.WithCancel(context.Background())
		p.stop, p.stopped = cancel, make(chan struct{})
		go p.poll(ctx, p.stopped)
	}
	return nil
}

// Shutdown stops the quota poller and waits for it to exit.
func (p *Plugin) Shutdown() {
	p.lifecycle.Lock()
	stop, stopped := p.stop, p.stopped
	p.stop, p.stopped = nil, nil
	p.lifecycle.Unlock()
	if stop != nil {
		stop()
		<-stopped
	}
}

type capabilities struct {
	Scheduler                 bool `json:"scheduler"`
	SchedulerAcrossPriorities bool `json:"scheduler_across_priorities"`
	ManagementAPI             bool `json:"management_api"`
	UsagePlugin               bool `json:"usage_plugin"`
	ResponseInterceptor       bool `json:"response_interceptor"`
}

type registration struct {
	SchemaVersion uint32             `json:"schema_version"`
	Metadata      pluginapi.Metadata `json:"metadata"`
	Capabilities  capabilities       `json:"capabilities"`
}

func registrationInfo() registration {
	return registration{
		// Schema 11 is the first schema introduced after ExcludeCandidates.
		// Earlier hosts could silently ignore the policy on an unhandled pick.
		SchemaVersion: pluginabi.SchemaVersionSchedulerPickCancel,
		Metadata: pluginapi.Metadata{
			Name:             "Subscription Sharing",
			Version:          Version,
			Author:           "Arul Agrawal",
			GitHubRepository: "https://github.com/arulagrawal/cpa-subscription-sharing",
			Logo:             "https://raw.githubusercontent.com/arulagrawal/cpa-subscription-sharing/main/assets/logo.png",
			ConfigFields: []pluginapi.ConfigField{
				{Name: "fail_closed_empty_caller_scope", Type: pluginapi.ConfigFieldTypeBoolean, Default: true,
					Description: "Reject requests without a client key, such as /v1/realtime, while any key is scoped."},
				{Name: "quota_refresh_interval_minutes", Type: pluginapi.ConfigFieldTypeInteger, Default: 5,
					Description: "Minutes between quota reads of each shared connection."},
				{Name: "quota_max_age_minutes", Type: pluginapi.ConfigFieldTypeInteger, Default: 15,
					Description: "Minutes a quota reading stays valid for borrowing."},
				{Name: "data_dir", Type: pluginapi.ConfigFieldTypeString, Default: "",
					Description: "Directory for routing state and usage history. Empty uses ~/.cli-proxy-api/plugin-data/cpa-subscription-sharing."},
				{Name: "model_pricing", Type: pluginapi.ConfigFieldTypeObject,
					Description: "USD per million tokens by model-name substring, overriding the built-in table: {input, output, cache_read, cache_write}."},
			},
		},
		Capabilities: capabilities{Scheduler: true, SchedulerAcrossPriorities: true, ManagementAPI: true, UsagePlugin: true, ResponseInterceptor: true},
	}
}

// Handle dispatches one RPC call and returns its envelope.
func (p *Plugin) Handle(method string, request []byte) []byte {
	result, err := p.handle(method, request)
	if err != nil {
		return errorEnvelope("plugin_error", err.Error())
	}
	return result
}

func (p *Plugin) handle(method string, request []byte) ([]byte, error) {
	switch method {
	case pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure:
		if err := p.configure(request); err != nil {
			return nil, err
		}
		return okEnvelope(registrationInfo())
	case pluginabi.MethodPluginQuiesce:
		return okEnvelope(struct{}{})
	case pluginabi.MethodPluginShutdown:
		p.Shutdown()
		return okEnvelope(struct{}{})
	}
	if p.cfg.Load() == nil {
		return nil, errors.New("plugin is not registered")
	}
	switch method {
	case pluginabi.MethodSchedulerPick:
		var req pluginapi.SchedulerPickRequest
		if err := json.Unmarshal(request, &req); err != nil {
			return nil, err
		}
		return okEnvelope(p.pick(req))
	case pluginabi.MethodUsageHandle:
		var record pluginapi.UsageRecord
		if err := json.Unmarshal(request, &record); err != nil {
			return nil, err
		}
		if err := p.observeUsage(record); err != nil {
			return nil, err
		}
		return okEnvelope(struct{}{})
	case pluginabi.MethodResponseInterceptAfter:
		resp, err := p.interceptResponse(request)
		if err != nil {
			return nil, err
		}
		return okEnvelope(resp)
	case pluginabi.MethodManagementRegister:
		return okEnvelope(managementRegistration())
	case pluginabi.MethodManagementHandle:
		var req pluginapi.ManagementRequest
		if err := json.Unmarshal(request, &req); err != nil {
			return nil, err
		}
		return okEnvelope(p.serveManagement(req))
	default:
		return errorEnvelope("unknown_method", "unknown method: "+method), nil
	}
}

func (p *Plugin) pick(req pluginapi.SchedulerPickRequest) pluginapi.SchedulerPickResponse {
	cfg := p.config()
	state := p.stores.Load().state.Load()
	in := pickInput{
		state:           state,
		readings:        p.quota.Readings(),
		failClosedEmpty: cfg.FailClosedEmptyCallerScope,
		maxAge:          cfg.maxAge(),
		now:             p.now(),
	}
	if policy, ok := state.Keys[metadataString(req.Options.Metadata, callerScopeKey)]; ok {
		in.authIDs = p.auths.Resolve(p, append(append([]string(nil), policy.Primary...), policy.Shared...))
	}
	return decide(req, in)
}

// observeUsage records one request's attribution and any quota the upstream reported.
func (p *Plugin) observeUsage(record pluginapi.UsageRecord) error {
	index := strings.TrimSpace(record.AuthIndex)
	if index == "" {
		return nil
	}
	now := p.now()
	at := record.RequestedAt
	if at.IsZero() || at.After(now) {
		at = now
	}
	tokens := record.Detail.TotalTokens
	if tokens == 0 {
		tokens = record.Detail.InputTokens + record.Detail.OutputTokens + record.Detail.CacheReadTokens + record.Detail.CacheCreationTokens
	}
	if obs, ok := parseUnifiedHeaders(record.ResponseHeaders, now.UnixMilli()); ok {
		p.quota.Observe(index, obs)
	}
	return p.stores.Load().usage.Append(usageEvent{
		At:        at.UnixMilli(),
		Scope:     CallerScope(record.APIKey),
		AuthIndex: index,
		Model:     record.Model,
		Requests:  1,
		Tokens:    tokens,
		Cost:      p.pricing.Load().cost(record.Model, record.Detail),
	})
}

type envelope struct {
	OK     bool             `json:"ok"`
	Result json.RawMessage  `json:"result,omitempty"`
	Error  *pluginabi.Error `json:"error,omitempty"`
}

func okEnvelope(value any) ([]byte, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return json.Marshal(envelope{OK: true, Result: raw})
}

func errorEnvelope(code, message string) []byte {
	raw, _ := json.Marshal(envelope{Error: pluginabi.NewError(code, message)})
	return raw
}

// callHost performs one host callback and decodes its result.
func callHost[T any](host Host, method string, payload any) (T, error) {
	var out T
	raw, err := json.Marshal(payload)
	if err != nil {
		return out, err
	}
	response, err := host.Call(method, raw)
	if err != nil {
		return out, fmt.Errorf("%s: %w", method, err)
	}
	var env envelope
	if err := json.Unmarshal(response, &env); err != nil {
		return out, fmt.Errorf("%s: %w", method, err)
	}
	if !env.OK {
		if env.Error != nil {
			return out, fmt.Errorf("%s: %s", method, env.Error.Message)
		}
		return out, fmt.Errorf("%s failed", method)
	}
	if err := json.Unmarshal(env.Result, &out); err != nil {
		return out, fmt.Errorf("%s: %w", method, err)
	}
	return out, nil
}

// apiKeySource marks a connection CPA builds from an API key in its config.
const apiKeySource = "config"

// listAuths returns every connection CPA routes to. host.auth.list carries only
// credential files, so API-key connections from CPA's config come from
// host.auth.models, which lists every credential the auth manager holds.
func (p *Plugin) listAuths() ([]pluginapi.HostAuthFileEntry, error) {
	files, err := callHost[struct {
		Files []pluginapi.HostAuthFileEntry `json:"files"`
	}](p.host, pluginabi.MethodHostAuthList, struct{}{})
	if err != nil {
		return nil, err
	}
	all, err := callHost[pluginapi.HostAuthModelsResponse](p.host, pluginabi.MethodHostAuthModels, pluginapi.HostAuthModelsRequest{})
	if err != nil {
		return files.Files, nil
	}
	listed := make(map[string]bool, len(files.Files))
	for _, entry := range files.Files {
		listed[entry.ID] = true
	}
	entries := files.Files
	for _, credential := range all.Credentials {
		if listed[credential.ID] || credential.AuthIndex == "" {
			continue
		}
		entries = append(entries, pluginapi.HostAuthFileEntry{
			ID:        credential.ID,
			AuthIndex: credential.AuthIndex,
			Name:      credential.ID,
			Provider:  credential.Provider,
			Source:    apiKeySource,
		})
	}
	return entries, nil
}

func (p *Plugin) logf(level, format string, args ...any) {
	payload, _ := json.Marshal(map[string]any{"level": level, "message": PluginID + ": " + fmt.Sprintf(format, args...)})
	_, _ = p.host.Call(pluginabi.MethodHostLog, payload)
}
