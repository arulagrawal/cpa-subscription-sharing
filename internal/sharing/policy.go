package sharing

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// CallerScope is CPA's irreversible digest of a downstream client API key
// (sdk/cliproxy/session.CallerScope). Policies are keyed by it so no raw key is stored.
func CallerScope(apiKey string) string {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("cli-proxy-api:caller-scope:v1\x00" + apiKey))
	return hex.EncodeToString(sum[:])
}

const (
	DefaultOthersFiveHour = 50
	DefaultOthersWeekly   = 25
)

// KeyPolicy restricts one client key to its own connections first and the shared
// connections it may borrow after them, in order.
type KeyPolicy struct {
	Label   string   `json:"label,omitempty"`
	Primary []string `json:"primary"`
	Shared  []string `json:"shared,omitempty"`
}

// Limits caps what every key that does not own a connection may use of it together,
// as a percentage of each upstream window. Nil means the default.
type Limits struct {
	OthersFiveHour *int `json:"others_five_hour,omitempty"`
	OthersWeekly   *int `json:"others_weekly,omitempty"`
}

// State is the plugin's persisted routing table. Revision increases on every write.
type State struct {
	Revision    int64                `json:"revision"`
	Keys        map[string]KeyPolicy `json:"keys"`
	Connections map[string]Limits    `json:"connections,omitempty"`
}

// OthersLimits resolves a connection's limits with defaults applied.
func (s State) OthersLimits(authIndex string) (fiveHour, weekly int) {
	limits := s.Connections[authIndex]
	fiveHour, weekly = DefaultOthersFiveHour, DefaultOthersWeekly
	if limits.OthersFiveHour != nil {
		fiveHour = *limits.OthersFiveHour
	}
	if limits.OthersWeekly != nil {
		weekly = *limits.OthersWeekly
	}
	return fiveHour, weekly
}

// Owners returns the caller scopes holding authIndex as a primary connection.
func (s State) Owners(authIndex string) map[string]bool {
	owners := make(map[string]bool)
	for scope, policy := range s.Keys {
		for _, index := range policy.Primary {
			if index == authIndex {
				owners[scope] = true
			}
		}
	}
	return owners
}

// SharedIndexes returns every connection some key may borrow.
func (s State) SharedIndexes() map[string]bool {
	indexes := make(map[string]bool)
	for _, policy := range s.Keys {
		for _, index := range policy.Shared {
			indexes[index] = true
		}
	}
	return indexes
}

func validScope(scope string) bool {
	digest, err := hex.DecodeString(scope)
	return err == nil && len(digest) == sha256.Size && scope == strings.ToLower(scope)
}

func validIndex(index string) bool {
	return index != "" && strings.TrimSpace(index) == index
}

func validPercent(limit *int) bool {
	return limit == nil || (*limit >= 0 && *limit <= 100)
}

// Validate enforces the fork's rules: every scoped key has a primary connection, no
// connection appears twice in one key, and limits are percentages.
func (s State) Validate() error {
	for index, limits := range s.Connections {
		if !validIndex(index) {
			return errors.New("invalid shared connection limit")
		}
		if !validPercent(limits.OthersFiveHour) || !validPercent(limits.OthersWeekly) {
			return errors.New("connection sharing limits must be between 0 and 100 percent")
		}
	}
	for scope, policy := range s.Keys {
		if !validScope(scope) {
			return errors.New("invalid caller scope")
		}
		if len(policy.Label) > 64 {
			return errors.New("key label is too long")
		}
		if len(policy.Primary) == 0 {
			return errors.New("client key routing requires a primary connection")
		}
		seen := make(map[string]bool, len(policy.Primary)+len(policy.Shared))
		for _, index := range policy.Primary {
			if !validIndex(index) || seen[index] {
				return fmt.Errorf("invalid or duplicate primary connection %q", index)
			}
			seen[index] = true
		}
		for _, index := range policy.Shared {
			if !validIndex(index) || seen[index] {
				return fmt.Errorf("invalid or duplicate shared connection %q", index)
			}
			seen[index] = true
		}
	}
	return nil
}
