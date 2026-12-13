//go:build cgo && (linux || darwin)

package abitest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const base = "/v0/management/cpa-subscription-sharing"

func scope(key string) string {
	sum := sha256.Sum256([]byte("cli-proxy-api:caller-scope:v1\x00" + key))
	return hex.EncodeToString(sum[:])
}

func envelope(result any) []byte {
	raw, _ := json.Marshal(result)
	out, _ := json.Marshal(map[string]any{"ok": true, "result": json.RawMessage(raw)})
	return out
}

// fakeCPA answers the host callbacks the plugin makes.
func fakeCPA(method string, payload []byte) []byte {
	now := time.Now()
	switch method {
	case "host.auth.list":
		return envelope(map[string]any{"files": []pluginapi.HostAuthFileEntry{
			{ID: "id-own", AuthIndex: "own", Name: "own.json", Provider: "claude"},
			{ID: "id-lend", AuthIndex: "lend", Name: "lend.json", Provider: "claude"},
		}})
	case "host.auth.get":
		return envelope(pluginapi.HostAuthGetResponse{AuthIndex: "lend", JSON: json.RawMessage(`{"access_token":"tok"}`)})
	case "host.http.do":
		body := fmt.Sprintf(`{"five_hour":{"utilization":10,"resets_at":%q},"seven_day":{"utilization":5,"resets_at":%q}}`,
			now.Add(time.Hour).Format(time.RFC3339), now.Add(72*time.Hour).Format(time.RFC3339))
		return envelope(pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(body)})
	default:
		return envelope(struct{}{})
	}
}

func buildLibrary(t *testing.T) string {
	t.Helper()
	ext := "so"
	if runtime.GOOS == "darwin" {
		ext = "dylib"
	}
	out := filepath.Join(t.TempDir(), "cpa-subscription-sharing."+ext)
	cmd := exec.Command("go", "build", "-buildmode=c-shared", "-o", out, ".")
	cmd.Dir = "../.."
	cmd.Env = append(os.Environ(), "CGO_ENABLED=1")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, output)
	}
	return out
}

type driver struct {
	t      *testing.T
	plugin *Plugin
}

func (d driver) call(method string, payload any) json.RawMessage {
	d.t.Helper()
	raw, _ := json.Marshal(payload)
	out, err := d.plugin.Call(method, raw)
	if err != nil {
		d.t.Fatal(err)
	}
	var env struct {
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(out, &env); err != nil || !env.OK {
		d.t.Fatalf("%s: %s", method, out)
	}
	return env.Result
}

func (d driver) manage(method, path string, body any) (int, []byte) {
	d.t.Helper()
	req := pluginapi.ManagementRequest{Method: method, Path: path}
	if body != nil {
		req.Body, _ = json.Marshal(body)
	}
	var resp pluginapi.ManagementResponse
	if err := json.Unmarshal(d.call("management.handle", req), &resp); err != nil {
		d.t.Fatal(err)
	}
	return resp.StatusCode, resp.Body
}

func (d driver) revision() int64 {
	_, body := d.manage("GET", base+"/state", nil)
	var state struct {
		Revision int64 `json:"revision"`
	}
	_ = json.Unmarshal(body, &state)
	return state.Revision
}

func (d driver) pick(key string, candidates ...string) pluginapi.SchedulerPickResponse {
	d.t.Helper()
	metadata := map[string]any{}
	if key != "" {
		metadata["caller_scope"] = scope(key)
	}
	req := map[string]any{"Provider": "claude", "Options": map[string]any{"Metadata": metadata}, "host_callback_id": "cb-1"}
	var list []map[string]string
	for _, id := range candidates {
		list = append(list, map[string]string{"ID": id, "Provider": "claude"})
	}
	req["Candidates"] = list
	var resp pluginapi.SchedulerPickResponse
	if err := json.Unmarshal(d.call("scheduler.pick", req), &resp); err != nil {
		d.t.Fatal(err)
	}
	return resp
}

func TestLibraryAcrossCABI(t *testing.T) {
	library := buildLibrary(t)
	plugin, err := Load(library, fakeCPA)
	if err != nil {
		t.Fatal(err)
	}
	defer plugin.Shutdown()
	d := driver{t: t, plugin: plugin}
	dataDir := t.TempDir()

	var reg struct {
		SchemaVersion uint32          `json:"schema_version"`
		Metadata      map[string]any  `json:"metadata"`
		Capabilities  map[string]bool `json:"capabilities"`
	}
	_ = json.Unmarshal(d.call("plugin.register", map[string]any{"config_yaml": []byte("data_dir: " + dataDir + "\n"), "schema_version": 11}), &reg)
	if reg.SchemaVersion < 11 || reg.Metadata["Name"] != "Subscription Sharing" ||
		!reg.Capabilities["scheduler"] || !reg.Capabilities["scheduler_across_priorities"] || !reg.Capabilities["management_api"] || !reg.Capabilities["usage_plugin"] {
		t.Fatalf("registration = %+v", reg)
	}

	var routes struct {
		Routes    []map[string]string `json:"routes"`
		Resources []map[string]string `json:"resources"`
	}
	_ = json.Unmarshal(d.call("management.register", map[string]any{"BasePath": "/v0/management"}), &routes)
	if len(routes.Routes) != 5 || routes.Resources[0]["Path"] != "/console" {
		t.Fatalf("management routes = %+v", routes)
	}
	if status, body := d.manage("GET", "/v0/resource/plugins/cpa-subscription-sharing/console", nil); status != 200 || !strings.Contains(string(body), "Subscription Sharing") {
		t.Fatalf("console = %d", status)
	}

	if status, body := d.manage("PUT", base+"/keys/policy", map[string]any{
		"revision": d.revision(), "caller_scope": scope("sk-team"), "label": "sk-...team", "primary": []string{"own"}, "shared": []string{"lend"},
	}); status != 200 {
		t.Fatalf("PUT policy = %d %s", status, body)
	}
	if status, body := d.manage("POST", base+"/quota/refresh", map[string]string{"auth_index": "lend"}); status != 200 {
		t.Fatalf("refresh = %d %s", status, body)
	}
	d.call("usage.handle", map[string]any{
		"APIKey": "sk-team", "AuthIndex": "lend", "Model": "claude-sonnet-4-5", "RequestedAt": time.Now(),
		"Detail": map[string]int64{"InputTokens": 100, "OutputTokens": 50, "TotalTokens": 150},
	})

	if resp := d.pick("sk-team", "id-own", "id-lend", "other"); resp.Handled || resp.AuthID != "" || len(resp.ExcludeCandidates) != 1 || resp.ExcludeCandidates[0] != "other" {
		t.Fatalf("filtered pool = %+v", resp)
	}
	if resp := d.pick("sk-team", "id-lend"); resp.Handled || resp.Reject || len(resp.ExcludeCandidates) != 0 {
		t.Fatalf("shared pick = %+v", resp)
	}
	if resp := d.pick(""); !resp.Reject || resp.RejectHTTPStatus != 503 || resp.RejectCode != "scoped_connection_unavailable" {
		t.Fatalf("empty scope pick = %+v", resp)
	}
	if resp := d.pick("sk-free", "id-own"); resp.Handled {
		t.Fatalf("unscoped pick = %+v", resp)
	}

	_, body := d.manage("GET", base+"/state", nil)
	var state struct {
		Usage map[string]struct {
			Requests       int64 `json:"requests"`
			BorrowedTokens int64 `json:"borrowed_tokens"`
		} `json:"usage"`
	}
	_ = json.Unmarshal(body, &state)
	if got := state.Usage[scope("sk-team")]; got.Requests != 1 || got.BorrowedTokens != 150 {
		t.Fatalf("usage = %+v", got)
	}
	raw, _ := os.ReadFile(filepath.Join(dataDir, "state.json"))
	if strings.Contains(string(raw), "sk-team\"") || !strings.Contains(string(raw), scope("sk-team")) {
		t.Fatalf("state.json = %s", raw)
	}
}
