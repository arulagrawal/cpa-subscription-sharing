package sharing

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestRegistration(t *testing.T) {
	h := newHarness(t, "")
	var reg struct {
		SchemaVersion uint32             `json:"schema_version"`
		Metadata      pluginapi.Metadata `json:"metadata"`
		Capabilities  map[string]bool    `json:"capabilities"`
	}
	if err := json.Unmarshal(h.call("plugin.reconfigure", map[string]any{"config_yaml": []byte("data_dir: " + h.dir)}), &reg); err != nil {
		t.Fatal(err)
	}
	if reg.SchemaVersion < 11 {
		t.Errorf("schema_version = %d, unsafe without candidate exclusions", reg.SchemaVersion)
	}
	for _, capability := range []string{"scheduler", "scheduler_across_priorities", "management_api", "usage_plugin"} {
		if !reg.Capabilities[capability] {
			t.Errorf("capability %s not declared", capability)
		}
	}
	fields := map[string]any{}
	for _, field := range reg.Metadata.ConfigFields {
		fields[field.Name] = field.Default
	}
	if fields["fail_closed_empty_caller_scope"] != true || fields["quota_refresh_interval_minutes"] != float64(5) || fields["quota_max_age_minutes"] != float64(15) {
		t.Errorf("config field defaults = %v", fields)
	}
}

func TestInvalidConfigIsRejected(t *testing.T) {
	plugin := New(&fakeHost{})
	raw, _ := json.Marshal(map[string]any{"config_yaml": []byte("quota_max_age_minutes: 0\ndata_dir: " + t.TempDir())})
	var env envelope
	_ = json.Unmarshal(plugin.Handle("plugin.register", raw), &env)
	if env.OK {
		t.Fatal("accepted a zero max age")
	}
}

func TestManagementRegistration(t *testing.T) {
	h := newHarness(t, "")
	var reg struct {
		Routes    []map[string]string `json:"routes"`
		Resources []map[string]string `json:"resources"`
	}
	if err := json.Unmarshal(h.call("management.register", pluginapi.ManagementRegistrationRequest{}), &reg); err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, r := range reg.Routes {
		got[r["Method"]+" "+r["Path"]] = true
	}
	for _, want := range []string{"GET /state", "PUT /keys/policy", "DELETE /keys/policy", "PUT /connections/sharing", "POST /quota/refresh"} {
		parts := strings.SplitN(want, " ", 2)
		if !got[parts[0]+" "+managementBase+parts[1]] {
			t.Errorf("route %s not registered: %v", want, got)
		}
	}
	console := reg.Resources[0]
	if console["Path"] != "/console" || console["Menu"] != "Subscription Sharing" || console["Description"] != "Per-key connection routing and shared quota limits." {
		t.Errorf("console resource = %v", console)
	}
}

func TestResources(t *testing.T) {
	h := newHarness(t, "")
	status, body := h.manage("GET", resourceBase+"/console", nil)
	if status != 200 || !strings.Contains(string(body), "<html") {
		t.Fatalf("console = %d", status)
	}
	status, body = h.manage("GET", resourceBase+"/omc.json", nil)
	if status != 200 || !json.Valid(body) {
		t.Fatalf("omc.json = %d %s", status, body)
	}
	if status, _ := h.manage("GET", managementBase+"/nope", nil); status != 404 {
		t.Fatalf("unknown route = %d", status)
	}
}

func TestPolicyValidation(t *testing.T) {
	h := newHarness(t, "")
	scope := CallerScope("sk-team")
	tests := []struct {
		name string
		body map[string]any
	}{
		{"no primary", map[string]any{"caller_scope": scope, "primary": []string{}}},
		{"duplicate primary", map[string]any{"caller_scope": scope, "primary": []string{"own", "own"}}},
		{"primary also shared", map[string]any{"caller_scope": scope, "primary": []string{"own"}, "shared": []string{"own"}}},
		{"duplicate shared", map[string]any{"caller_scope": scope, "primary": []string{"own"}, "shared": []string{"lend", "lend"}}},
		{"padded index", map[string]any{"caller_scope": scope, "primary": []string{" own"}}},
		{"raw key as scope", map[string]any{"caller_scope": "sk-team", "primary": []string{"own"}}},
		{"uppercase scope", map[string]any{"caller_scope": strings.ToUpper(scope), "primary": []string{"own"}}},
		{"unknown field", map[string]any{"caller_scope": scope, "primary": []string{"own"}, "api_key": "sk-team"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.body["revision"] = 0
			if status, body := h.manage("PUT", managementBase+"/keys/policy", tc.body); status != 400 {
				t.Fatalf("status = %d %s, want 400", status, body)
			}
		})
	}
	if view := h.state(); view.Revision != 0 || len(view.Keys) != 0 {
		t.Fatalf("rejected writes changed state: %+v", view)
	}
}

func TestSharingLimitValidation(t *testing.T) {
	h := newHarness(t, "")
	for _, body := range []map[string]any{
		{"auth_index": "lend", "others_five_hour": 101, "others_weekly": 25},
		{"auth_index": "lend", "others_five_hour": 50, "others_weekly": -1},
		{"auth_index": "lend", "others_five_hour": 50},
		{"auth_index": "lend", "others_five_hour": 50.5, "others_weekly": 25},
		{"auth_index": "", "others_five_hour": 50, "others_weekly": 25},
	} {
		body["revision"] = 0
		if status, resp := h.manage("PUT", managementBase+"/connections/sharing", body); status != 400 {
			t.Errorf("%v: status = %d %s, want 400", body, status, resp)
		}
	}
	status, _ := h.manage("PUT", managementBase+"/connections/sharing", map[string]any{"revision": 0, "auth_index": "lend", "others_five_hour": 0, "others_weekly": 100})
	if status != 200 {
		t.Fatalf("bounds rejected: %d", status)
	}
	lend := connection(t, h.state(), "lend")
	if lend.OthersFiveHour != 0 || lend.OthersWeekly != 100 {
		t.Fatalf("limits = %d/%d", lend.OthersFiveHour, lend.OthersWeekly)
	}
	if own := connection(t, h.state(), "own"); own.OthersFiveHour != 50 || own.OthersWeekly != 25 {
		t.Fatalf("defaults = %d/%d, want 50/25", own.OthersFiveHour, own.OthersWeekly)
	}
}

func TestRevisionConflict(t *testing.T) {
	h := newHarness(t, "")
	h.setPolicy("sk-team", []string{"own"}, nil)
	status, _ := h.manage("PUT", managementBase+"/keys/policy", map[string]any{
		"revision": 0, "caller_scope": CallerScope("sk-other"), "primary": []string{"own"},
	})
	if status != 409 {
		t.Fatalf("stale write = %d, want 409", status)
	}
}

func TestDeletePolicy(t *testing.T) {
	h := newHarness(t, "")
	h.setPolicy("sk-team", []string{"own"}, nil)
	status, body := h.manage("DELETE", managementBase+"/keys/policy", map[string]any{"revision": h.state().Revision, "caller_scope": CallerScope("sk-team")})
	if status != 200 {
		t.Fatalf("DELETE = %d %s", status, body)
	}
	if len(h.state().Keys) != 0 {
		t.Fatal("policy remains")
	}
	if resp := h.pick("sk-team", nil, "id-lend"); resp.Handled {
		t.Fatalf("deleted policy still routes: %+v", resp)
	}
}

func TestQuotaRefreshErrors(t *testing.T) {
	h := newHarness(t, "")
	h.host.auths = append(h.host.auths, pluginapi.HostAuthFileEntry{ID: "id-codex", AuthIndex: "codex", Provider: "codex"})
	if status, _ := h.manage("POST", managementBase+"/quota/refresh", map[string]string{"auth_index": "codex"}); status != 400 {
		t.Fatalf("non-Claude refresh = %d, want 400", status)
	}
	h.host.usageStatus = 401
	status, body := h.manage("POST", managementBase+"/quota/refresh", map[string]string{"auth_index": "lend"})
	if status != 502 || !strings.Contains(string(body), "401") {
		t.Fatalf("failed upstream read = %d %s", status, body)
	}
	if got := connection(t, h.state(), "lend").LastError; !strings.Contains(got, "401") {
		t.Fatalf("last error = %q", got)
	}
}

func TestCanShareOnlyClaudeFileConnections(t *testing.T) {
	h := newHarness(t, "")
	h.host.auths = append(h.host.auths,
		pluginapi.HostAuthFileEntry{ID: "id-codex", AuthIndex: "codex", Provider: "codex"},
		pluginapi.HostAuthFileEntry{ID: "id-mem", AuthIndex: "mem", Provider: "claude", RuntimeOnly: true},
	)
	view := h.state()
	for index, want := range map[string]bool{"lend": true, "codex": false, "mem": false} {
		if got := connection(t, view, index).CanShare; got != want {
			t.Errorf("%s can_share = %v, want %v", index, got, want)
		}
	}
}

func assertNoSecret(t *testing.T, dir, secret string) {
	t.Helper()
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(raw), secret) {
			t.Errorf("%s contains a raw client key", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
