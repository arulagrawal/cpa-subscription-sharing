package sharing

import (
	"encoding/json"
	"slices"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// interceptHead is the part of a response interception the plugin reads before it
// decides to touch the body. Execution responses can be large and are never changed.
type interceptHead struct {
	Kind     string
	Metadata map[string]any
}

// interceptResponse narrows a scoped key's model list to the models its connections
// serve. Every other response, and every unscoped key, passes through unchanged.
func (p *Plugin) interceptResponse(request []byte) (pluginapi.ResponseInterceptResponse, error) {
	var head interceptHead
	if err := json.Unmarshal(request, &head); err != nil {
		return pluginapi.ResponseInterceptResponse{}, err
	}
	if head.Kind != pluginapi.ResponseInterceptKindModelList {
		return pluginapi.ResponseInterceptResponse{}, nil
	}
	policy, ok := p.stores.Load().state.Load().Keys[metadataString(head.Metadata, callerScopeKey)]
	if !ok {
		return pluginapi.ResponseInterceptResponse{}, nil
	}
	var req pluginapi.ResponseInterceptRequest
	if err := json.Unmarshal(request, &req); err != nil {
		return pluginapi.ResponseInterceptResponse{}, err
	}
	allowed := p.allowedModels(append(append([]string(nil), policy.Primary...), policy.Shared...))
	body, err := filterModelList(req.Body, allowed)
	if err != nil {
		return pluginapi.ResponseInterceptResponse{}, err
	}
	return pluginapi.ResponseInterceptResponse{Body: body}, nil
}

// allowedModels is the set of model IDs the given connections have registered. When
// the host cannot answer, the set is empty so a scoped key never sees more than it may use.
func (p *Plugin) allowedModels(authIndexes []string) map[string]bool {
	allowed := map[string]bool{}
	all, err := callHost[pluginapi.HostAuthModelsResponse](p.host, pluginabi.MethodHostAuthModels, pluginapi.HostAuthModelsRequest{})
	if err != nil {
		p.logf("warn", "model list left empty for a scoped key: %v", err)
		return allowed
	}
	for _, credential := range all.Credentials {
		if !slices.Contains(authIndexes, credential.AuthIndex) {
			continue
		}
		for _, model := range credential.Models {
			allowed[model] = true
		}
	}
	return allowed
}

// filterModelList keeps the entries of an OpenAI, Anthropic, or Codex model list whose
// id or slug is allowed. Other fields pass through untouched.
func filterModelList(body []byte, allowed map[string]bool) ([]byte, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, err
	}
	for _, field := range []string{"data", "models"} {
		raw, ok := doc[field]
		if !ok {
			continue
		}
		var entries []json.RawMessage
		if err := json.Unmarshal(raw, &entries); err != nil {
			return nil, err
		}
		kept := make([]json.RawMessage, 0, len(entries))
		for _, entry := range entries {
			var named struct {
				ID   string `json:"id"`
				Slug string `json:"slug"`
			}
			if json.Unmarshal(entry, &named) != nil {
				continue
			}
			id := named.ID
			if id == "" {
				id = named.Slug
			}
			if allowed[id] {
				kept = append(kept, entry)
			}
		}
		filtered, err := json.Marshal(kept)
		if err != nil {
			return nil, err
		}
		doc[field] = filtered
	}
	return json.Marshal(doc)
}
