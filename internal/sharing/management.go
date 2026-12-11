package sharing

import (
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	managementBase = "/v0/management/" + PluginID
	resourceBase   = "/v0/resource/plugins/" + PluginID
)

//go:embed web/index.html
var consoleHTML []byte

//go:embed web/omc.json
var omcDescriptor []byte

type route struct {
	method string
	path   string
	serve  func(*Plugin, pluginapi.ManagementRequest) pluginapi.ManagementResponse
}

// routes is the single table both management.register and management.handle read.
var routes = []route{
	{http.MethodGet, managementBase + "/state", (*Plugin).getState},
	{http.MethodPut, managementBase + "/keys/policy", (*Plugin).putKeyPolicy},
	{http.MethodDelete, managementBase + "/keys/policy", (*Plugin).deleteKeyPolicy},
	{http.MethodPut, managementBase + "/connections/sharing", (*Plugin).putConnectionSharing},
	{http.MethodPost, managementBase + "/quota/refresh", (*Plugin).postQuotaRefresh},
	{http.MethodGet, resourceBase + "/console", func(*Plugin, pluginapi.ManagementRequest) pluginapi.ManagementResponse {
		return raw(http.StatusOK, "text/html; charset=utf-8", consoleHTML)
	}},
	{http.MethodGet, resourceBase + "/omc.json", func(*Plugin, pluginapi.ManagementRequest) pluginapi.ManagementResponse {
		return raw(http.StatusOK, "application/json", omcDescriptor)
	}},
}

type managementRoute struct {
	Method string `json:"Method"`
	Path   string `json:"Path"`
}

type resourceRoute struct {
	Path        string `json:"Path"`
	Menu        string `json:"Menu,omitempty"`
	Description string `json:"Description,omitempty"`
}

func managementRegistration() any {
	var out struct {
		Routes    []managementRoute `json:"routes"`
		Resources []resourceRoute   `json:"resources"`
	}
	for _, r := range routes {
		if strings.HasPrefix(r.path, managementBase) {
			out.Routes = append(out.Routes, managementRoute{Method: r.method, Path: r.path})
		}
	}
	out.Resources = []resourceRoute{
		{Path: "/console", Menu: "Subscription Sharing", Description: "Per-key connection routing and shared quota limits."},
		{Path: "/omc.json"},
	}
	return out
}

func (p *Plugin) serveManagement(req pluginapi.ManagementRequest) pluginapi.ManagementResponse {
	path := strings.TrimSuffix(req.Path, "/")
	for _, r := range routes {
		if r.method == req.Method && r.path == path {
			return r.serve(p, req)
		}
	}
	return jsonError(http.StatusNotFound, "not found")
}

func raw(status int, contentType string, body []byte) pluginapi.ManagementResponse {
	return pluginapi.ManagementResponse{
		StatusCode: status,
		Headers:    http.Header{"Content-Type": {contentType}, "Cache-Control": {"no-store"}},
		Body:       body,
	}
}

func jsonResponse(status int, value any) pluginapi.ManagementResponse {
	body, err := json.Marshal(value)
	if err != nil {
		return jsonError(http.StatusInternalServerError, err.Error())
	}
	return raw(status, "application/json", body)
}

func jsonError(status int, message string) pluginapi.ManagementResponse {
	return jsonResponse(status, map[string]string{"error": message})
}

// decodeBody parses a JSON request body into dst, rejecting unknown fields.
func decodeBody(req pluginapi.ManagementRequest, dst any) error {
	decoder := json.NewDecoder(strings.NewReader(string(req.Body)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return errors.New("invalid request body")
	}
	return nil
}

// ConnectionView is one credential as the console shows it.
type ConnectionView struct {
	AuthIndex      string     `json:"auth_index"`
	Name           string     `json:"name"`
	Label          string     `json:"label,omitempty"`
	Email          string     `json:"email,omitempty"`
	Provider       string     `json:"provider"`
	ProviderLabel  string     `json:"provider_label"`
	Kind           string     `json:"kind"`
	Disabled       bool       `json:"disabled"`
	Unavailable    bool       `json:"unavailable"`
	CanShare       bool       `json:"can_share"`
	OthersFiveHour int        `json:"others_five_hour"`
	OthersWeekly   int        `json:"others_weekly"`
	Quota          *QuotaView `json:"quota,omitempty"`
	LastError      string     `json:"last_error,omitempty"`
}

// QuotaView is a connection's latest attributed reading and whether it can be borrowed.
type QuotaView struct {
	Reading
	Borrowable bool `json:"borrowable"`
}

// StateView is GET /state: the routing table, credentials, quota, and usage by scope.
type StateView struct {
	Revision                   int64                `json:"revision"`
	FailClosedEmptyCallerScope bool                 `json:"fail_closed_empty_caller_scope"`
	QuotaMaxAgeMinutes         int                  `json:"quota_max_age_minutes"`
	Keys                       map[string]KeyPolicy `json:"keys"`
	Connections                []ConnectionView     `json:"connections"`
	Usage                      map[string]KeyUsage  `json:"usage"`
	UsageWindowHours           int                  `json:"usage_window_hours"`
	ConnectionsError           string               `json:"connections_error,omitempty"`
}

const usageWindow = 7 * 24 * time.Hour

func (p *Plugin) stateView() StateView {
	cfg := p.config()
	s := p.stores.Load()
	state := s.state.Load()
	now := p.now()
	view := StateView{
		Revision:                   state.Revision,
		FailClosedEmptyCallerScope: cfg.FailClosedEmptyCallerScope,
		QuotaMaxAgeMinutes:         cfg.QuotaMaxAgeMinutes,
		Keys:                       state.Keys,
		Connections:                []ConnectionView{},
		Usage:                      s.usage.KeyUsages(state, now.Add(-usageWindow).UnixMilli()),
		UsageWindowHours:           int(usageWindow / time.Hour),
	}
	entries, err := p.auths.Entries(p)
	if err != nil {
		view.ConnectionsError = err.Error()
	}
	readings := p.quota.Readings()
	_, _, lastErrors := p.quota.snapshot()
	for _, entry := range entries {
		if strings.TrimSpace(entry.AuthIndex) == "" {
			continue
		}
		fiveHour, weekly := state.OthersLimits(entry.AuthIndex)
		provider := firstNonEmpty(entry.Provider, entry.Type)
		connection := ConnectionView{
			AuthIndex:      entry.AuthIndex,
			Name:           entry.Name,
			Label:          entry.Label,
			Email:          entry.Email,
			Provider:       strings.ToLower(provider),
			ProviderLabel:  providerLabel(provider),
			Kind:           "oauth",
			Disabled:       entry.Disabled,
			Unavailable:    entry.Unavailable,
			CanShare:       shareable(entry),
			OthersFiveHour: fiveHour,
			OthersWeekly:   weekly,
			LastError:      lastErrors[entry.AuthIndex],
		}
		if entry.Source == apiKeySource {
			connection.Kind, connection.Label = "api_key", apiKeyLabel(entry.ID)
		}
		if reading, ok := readings[entry.AuthIndex]; ok {
			connection.Quota = &QuotaView{Reading: reading, Borrowable: reading.Allows(fiveHour, weekly, cfg.maxAge(), now)}
		}
		view.Connections = append(view.Connections, connection)
	}
	sort.SliceStable(view.Connections, func(i, j int) bool {
		return view.Connections[i].Name < view.Connections[j].Name
	})
	return view
}

// apiKeyLabel names an API-key connection from CPA's credential ID: an
// OpenAI-compatible provider by its configured name, any other key by a short
// slice of its digest ("claude:apikey:ea2edd563901" reads "API key ea2edd56").
func apiKeyLabel(id string) string {
	parts := strings.Split(id, ":")
	if len(parts) >= 2 && parts[0] == "openai-compatibility" && parts[1] != "" {
		return parts[1]
	}
	digest := parts[len(parts)-1]
	if len(digest) > 8 {
		digest = digest[:8]
	}
	return "API key " + digest
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func (p *Plugin) getState(pluginapi.ManagementRequest) pluginapi.ManagementResponse {
	return jsonResponse(http.StatusOK, p.stateView())
}

// update applies a revision-checked change, republishes readings, and returns state.
func (p *Plugin) update(revision int64, mutate func(*State)) pluginapi.ManagementResponse {
	if _, err := p.stores.Load().state.Update(revision, mutate); err != nil {
		switch {
		case errors.Is(err, ErrRevisionConflict):
			return jsonError(http.StatusConflict, err.Error())
		case errors.Is(err, ErrInvalidState):
			return jsonError(http.StatusBadRequest, err.Error())
		default:
			return jsonError(http.StatusInternalServerError, err.Error())
		}
	}
	p.publish()
	return p.getState(pluginapi.ManagementRequest{})
}

func (p *Plugin) putKeyPolicy(req pluginapi.ManagementRequest) pluginapi.ManagementResponse {
	var body struct {
		Revision    int64    `json:"revision"`
		CallerScope string   `json:"caller_scope"`
		Label       string   `json:"label"`
		Primary     []string `json:"primary"`
		Shared      []string `json:"shared"`
	}
	if err := decodeBody(req, &body); err != nil {
		return jsonError(http.StatusBadRequest, err.Error())
	}
	return p.update(body.Revision, func(state *State) {
		state.Keys[body.CallerScope] = KeyPolicy{Label: body.Label, Primary: body.Primary, Shared: body.Shared}
	})
}

func (p *Plugin) deleteKeyPolicy(req pluginapi.ManagementRequest) pluginapi.ManagementResponse {
	var body struct {
		Revision    int64  `json:"revision"`
		CallerScope string `json:"caller_scope"`
	}
	if err := decodeBody(req, &body); err != nil {
		return jsonError(http.StatusBadRequest, err.Error())
	}
	return p.update(body.Revision, func(state *State) { delete(state.Keys, body.CallerScope) })
}

func (p *Plugin) putConnectionSharing(req pluginapi.ManagementRequest) pluginapi.ManagementResponse {
	var body struct {
		Revision       int64  `json:"revision"`
		AuthIndex      string `json:"auth_index"`
		OthersFiveHour *int   `json:"others_five_hour"`
		OthersWeekly   *int   `json:"others_weekly"`
	}
	if err := decodeBody(req, &body); err != nil {
		return jsonError(http.StatusBadRequest, err.Error())
	}
	if body.OthersFiveHour == nil || body.OthersWeekly == nil {
		return jsonError(http.StatusBadRequest, "others_five_hour and others_weekly are required")
	}
	return p.update(body.Revision, func(state *State) {
		state.Connections[body.AuthIndex] = Limits{OthersFiveHour: body.OthersFiveHour, OthersWeekly: body.OthersWeekly}
	})
}

func (p *Plugin) postQuotaRefresh(req pluginapi.ManagementRequest) pluginapi.ManagementResponse {
	var body struct {
		AuthIndex string `json:"auth_index"`
	}
	if err := decodeBody(req, &body); err != nil {
		return jsonError(http.StatusBadRequest, err.Error())
	}
	entries, err := p.auths.Entries(p)
	if err != nil {
		return jsonError(http.StatusBadGateway, err.Error())
	}
	if !slices.ContainsFunc(entries, func(entry pluginapi.HostAuthFileEntry) bool {
		return entry.AuthIndex == body.AuthIndex && shareable(entry)
	}) {
		return jsonError(http.StatusBadRequest, "only Claude connections can be read")
	}
	if err := p.refreshQuota(body.AuthIndex); err != nil {
		return jsonError(http.StatusBadGateway, err.Error())
	}
	p.publish()
	return p.getState(pluginapi.ManagementRequest{})
}
