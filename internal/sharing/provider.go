package sharing

import (
	"strings"
	"unicode"
)

// providerFamilyLabels names the provider keys CPA and its plugins put on a
// credential: an internal/constant provider, a config family's own name (its
// `{family}-api-key` list), the internal key of an OpenAI-compatible provider,
// or an auth file's `type`.
//
// Plugins register providers of their own, so the set is open. A key that is not
// listed still gets a label from title case, which is why a new CPA family needs
// no change here: it renders as its own word rather than as nothing.
var providerFamilyLabels = map[string]string{
	"antigravity":          "Antigravity",
	"aistudio":             "AI Studio",
	"claude":               "Claude",
	"codex":                "Codex",
	"copilot":              "Copilot",
	"devin":                "Devin",
	"gemini":               "Gemini",
	"gemini-cli":           "Gemini CLI",
	"gemini-interactions":  "Gemini Interactions",
	"interactions":         "Interactions",
	"kimi":                 "Kimi",
	"kimi-ai":              "Kimi",
	"kimi.ai":              "Kimi",
	"kimi.com":             "Kimi",
	"meta":                 "Meta",
	"openai":               "OpenAI",
	"openai-compatibility": "OpenAI-compatible",
	"openai-response":      "OpenAI Responses",
	"vertex":               "Vertex",
	"xai":                  "xAI",
}

// openAICompatiblePrefix is what CPA's util.OpenAICompatibleProviderKey puts in
// front of a compatibility provider's own name ("openai-compatible-kedaya").
const openAICompatiblePrefix = "openai-compatible-"

// providerLabel is the console's name for a credential's provider. An
// OpenAI-compatible provider carries its name in the key, so only the family
// shows in the label; the provider's own name reaches the console as the
// connection's name instead.
func providerLabel(provider string) string {
	key := strings.TrimSpace(provider)
	if label, ok := providerFamilyLabels[strings.ToLower(key)]; ok {
		return label
	}
	if strings.HasPrefix(strings.ToLower(key), openAICompatiblePrefix) {
		return providerFamilyLabels["openai-compatibility"]
	}
	// A plugin writes its own provider key and its casing is the brand's.
	if key != strings.ToLower(key) {
		return key
	}
	return titleWords(key)
}

// titleWords reads a provider key as words: "my-plugin" becomes "My Plugin".
func titleWords(key string) string {
	words := strings.FieldsFunc(key, func(r rune) bool { return r == '-' || r == '_' || r == '.' })
	for i, word := range words {
		runes := []rune(word)
		runes[0] = unicode.ToUpper(runes[0])
		words[i] = string(runes)
	}
	return strings.Join(words, " ")
}
