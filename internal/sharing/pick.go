package sharing

import (
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	callerScopeKey = pluginapi.CallerScopeMetadataKey
	// pinnedAuthKey is CPA's executor.PinnedAuthMetadataKey.
	pinnedAuthKey = "pinned_auth_id"
)

var scopedUnavailable = pluginapi.SchedulerPickResponse{
	Handled:          true,
	Reject:           true,
	RejectCode:       "scoped_connection_unavailable",
	RejectReason:     "no permitted upstream connection can serve this request",
	RejectHTTPStatus: http.StatusServiceUnavailable,
}

// pickInput is everything one scheduling decision reads.
type pickInput struct {
	state    State
	readings map[string]Reading
	// authIDs maps auth_index to auth ID; "" marks an index two credentials claim.
	authIDs         map[string]string
	failClosedEmpty bool
	maxAge          time.Duration
	now             time.Time
}

// allowedIndexes lists a key's primary connections, then each shared connection whose
// latest reading still lets non-owners borrow it.
func allowedIndexes(policy KeyPolicy, in pickInput) []string {
	allowed := append([]string(nil), policy.Primary...)
	for _, index := range policy.Shared {
		fiveHour, weekly := in.state.OthersLimits(index)
		if reading, ok := in.readings[index]; ok && reading.Allows(fiveHour, weekly, in.maxAge, in.now) {
			allowed = append(allowed, index)
		}
	}
	return allowed
}

func metadataString(metadata map[string]any, key string) string {
	value, _ := metadata[key].(string)
	return strings.TrimSpace(value)
}

// decide is the scheduler: unscoped keys go to CPA's built-in scheduler, scoped keys
// take the first permitted candidate in policy order, and anything else fails closed.
func decide(req pluginapi.SchedulerPickRequest, in pickInput) pluginapi.SchedulerPickResponse {
	scope := metadataString(req.Options.Metadata, callerScopeKey)
	if scope == "" {
		if in.failClosedEmpty && len(in.state.Keys) > 0 {
			return scopedUnavailable
		}
		return pluginapi.SchedulerPickResponse{}
	}
	policy, scoped := in.state.Keys[scope]
	if !scoped {
		return pluginapi.SchedulerPickResponse{}
	}
	available := make(map[string]bool, len(req.Candidates))
	for _, candidate := range req.Candidates {
		available[candidate.ID] = true
	}
	pin := metadataString(req.Options.Metadata, pinnedAuthKey)
	for _, index := range allowedIndexes(policy, in) {
		id := in.authIDs[index]
		if id == "" || !available[id] || (pin != "" && id != pin) {
			continue
		}
		return pluginapi.SchedulerPickResponse{Handled: true, AuthID: id}
	}
	return scopedUnavailable
}
