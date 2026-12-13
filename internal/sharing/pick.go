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

// Return exclusions without claiming the pick so CPA applies its configured selector.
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
	pin := metadataString(req.Options.Metadata, pinnedAuthKey)
	allowed := make(map[string]bool, len(policy.Primary)+len(policy.Shared))
	for _, index := range allowedIndexes(policy, in) {
		if id := in.authIDs[index]; id != "" && (pin == "" || id == pin) {
			allowed[id] = true
		}
	}
	var excluded []string
	for _, candidate := range req.Candidates {
		// CPA trims exclusions and drops empty IDs. Never delegate an ambiguous ID.
		if candidate.ID == "" || candidate.ID != strings.TrimSpace(candidate.ID) {
			return scopedUnavailable
		}
		if !allowed[candidate.ID] {
			excluded = append(excluded, candidate.ID)
		}
	}
	if len(excluded) == len(req.Candidates) {
		return scopedUnavailable
	}
	return pluginapi.SchedulerPickResponse{ExcludeCandidates: excluded}
}
