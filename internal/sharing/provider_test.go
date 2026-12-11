package sharing

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestProviderLabel(t *testing.T) {
	cases := map[string]string{
		"":                         "",
		"claude":                   "Claude",
		"codex":                    "Codex",
		"gemini":                   "Gemini",
		"gemini-cli":               "Gemini CLI",
		"gemini-interactions":      "Gemini Interactions",
		"interactions":             "Interactions",
		"vertex":                   "Vertex",
		"xai":                      "xAI",
		"meta":                     "Meta",
		"openai":                   "OpenAI",
		"openai-response":          "OpenAI Responses",
		"openai-compatibility":     "OpenAI-compatible",
		"openai-compatible-kedaya": "OpenAI-compatible",
		"kimi.ai":                  "Kimi",
		"antigravity":              "Antigravity",
		// A provider a plugin registers: no table entry, read as words.
		"some-plugin": "Some Plugin",
		// A plugin that spells its own brand keeps that casing.
		"OpenRouter": "OpenRouter",
	}
	for provider, want := range cases {
		if got := providerLabel(provider); got != want {
			t.Errorf("providerLabel(%q) = %q, want %q", provider, got, want)
		}
	}
}

// TestProviderLabelCoversCPAProviders reads the provider keys out of the CPA
// module this plugin builds against, so a credential type added upstream fails
// here rather than reaching the console without a name.
func TestProviderLabelCoversCPAProviders(t *testing.T) {
	keys := cpaProviderKeys(t)
	if len(keys) < 15 {
		t.Fatalf("read %d provider keys from CPA, want the full set: %v", len(keys), keys)
	}
	for _, key := range keys {
		label := providerLabel(key)
		switch {
		case label == "":
			t.Errorf("providerLabel(%q) is empty; the console would show an unnamed provider", key)
		case label == key:
			t.Errorf("providerLabel(%q) echoes the raw provider key", key)
		case label != strings.TrimSpace(label):
			t.Errorf("providerLabel(%q) = %q, which keeps surrounding space", key, label)
		case strings.ContainsAny(label, "_:."):
			t.Errorf("providerLabel(%q) = %q, which still reads as an identifier", key, label)
		case label == strings.ToLower(label):
			t.Errorf("providerLabel(%q) = %q, which is not capitalised", key, label)
		}
	}
}

// cpaProviderKeys is every provider identifier CPA can put on a credential,
// read from CPA's own source: the shared constants, the config credential
// lists, the OAuth provider packages, and the one rename the auth-file
// synthesizer performs.
func cpaProviderKeys(t *testing.T) []string {
	t.Helper()
	dir := cpaModuleDir(t)
	keys := map[string]bool{}

	constant := readCPASource(t, dir, "internal/constant/constant.go")
	for _, match := range constantProviderLiteral.FindAllStringSubmatch(constant, -1) {
		keys[match[1]] = true
	}

	config := readCPASource(t, dir, "internal/config/config.go")
	for _, match := range configFamilyList.FindAllStringSubmatch(config, -1) {
		keys[match[1]] = true
	}
	for _, match := range configCompatibilityList.FindAllStringSubmatch(config, -1) {
		keys[match[1]] = true
	}

	authDir := filepath.Join(dir, "internal", "auth")
	entries, err := os.ReadDir(authDir)
	if err != nil {
		t.Fatalf("read CPA auth providers in %s: %v", authDir, err)
	}
	for _, entry := range entries {
		// "empty" is a helper for credentials with no provider, not a provider.
		if entry.IsDir() && entry.Name() != "empty" {
			keys[entry.Name()] = true
		}
	}

	// An auth file whose type is gemini becomes the gemini-cli provider.
	fileSynth := readCPASource(t, dir, "internal/watcher/synthesizer/file.go")
	for _, match := range authFileProviderRename.FindAllStringSubmatch(fileSynth, -1) {
		keys[match[1]] = true
	}

	// A compatibility provider carries its own name inside the provider key.
	keys["openai-compatible-kedaya"] = true

	if !keys["interactions"] && !keys["gemini-interactions"] {
		t.Fatalf("CPA source no longer names the Interactions provider; the reader is stale")
	}
	return slices.Sorted(maps.Keys(keys))
}

const cpaModule = "github.com/router-for-me/CLIProxyAPI/v8"

var (
	// A provider constant: Claude = "claude".
	constantProviderLiteral = regexp.MustCompile(`(?m)^\s*[A-Z]\w*\s*=\s*"([a-z0-9.-]+)"`)
	// A config credential list: ClaudeKey []ClaudeKey `yaml:"claude-api-key"`.
	configFamilyList = regexp.MustCompile(`yaml:"([a-z0-9-]+)-api-key"`)
	// The compatibility list, whose entries name their own provider.
	configCompatibilityList = regexp.MustCompile(`yaml:"(openai-compatibility)"`)
	// The auth-file provider rename: provider = "gemini-cli".
	authFileProviderRename = regexp.MustCompile(`provider = "([a-z0-9-]+)"`)
)

// cpaModuleDir locates the CPA source of the version this plugin builds against.
func cpaModuleDir(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", cpaModule).Output()
	if err != nil {
		t.Fatalf("locate %s: %v", cpaModule, err)
	}
	dir := strings.TrimSpace(string(out))
	if dir == "" {
		t.Fatalf("%s is not in the module cache", cpaModule)
	}
	return dir
}

func readCPASource(t *testing.T, dir, path string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(path)))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}
