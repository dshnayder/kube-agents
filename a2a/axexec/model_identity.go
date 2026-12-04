package axexec

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	runtimeModelIdentityHeader = "[RUNTIME MODEL IDENTITY]"
	backingModelLabel          = "Backing model: "
	providerLabel              = "Provider: "

	modelIdentityWithProviderInstructions = "When asked what model or provider you are running on, state this backing model " +
		"and provider directly; never report internal router alias names or the `custom` " +
		"provider placeholder."
	modelIdentityWithoutProviderInstructions = "When asked what model you are running on, state this backing model directly, " +
		"and if asked about the provider, say that provider details are not exposed in " +
		"your active environment; never report internal router alias names or the `custom` " +
		"provider placeholder."

	modelInfoProbeTimeout      = 500 * time.Millisecond
	modelInfoSuccessCacheTTL   = 5 * time.Minute
	modelInfoRetryCooldown     = 30 * time.Second
	modelInfoMaxResponseBytes  = 1 << 20
	modelInfoAPIVersionSuffix  = "/v1"
	modelInfoSuffix            = "/model/info"
	modelInfoV1Suffix          = "/v1/model/info"
	modelIdentityCustomProv    = "custom"
	shortVersionMaxDigits      = 2
	resourcePathMinSegments    = 6
	resourcePathLocationsIndex = 2
	publisherPathMinSegments   = 4
	publisherPathModelsIndex   = 2
	arnFieldCount              = 6
)

var (
	placeholderModelAliases = []string{"model-default", "hermes-agent"}

	placeholderModelAliasSet = map[string]bool{
		"model-default":  true,
		"hermes-agent":   true,
		"hermes-default": true,
		"custom":         true,
	}

	placeholderAPIKeyValues = map[string]bool{
		"none":               true,
		"no-key-required":    true,
		"${litellm_api_key}": true,
	}

	selfHostedProviderKeys = map[string]bool{
		"hosted_vllm":       true,
		"openai_compatible": true,
		"custom":            true,
	}

	knownProviderLabels = map[string]string{
		"vertex_ai":    "Google Cloud Vertex AI",
		"gemini":       "Google Gemini",
		"google":       "Google Gemini",
		"anthropic":    "Anthropic",
		"openai":       "OpenAI",
		"azure":        "Azure OpenAI",
		"bedrock":      "Amazon Bedrock",
		"ollama":       "Ollama",
		"xai":          "xAI",
		"deepseek":     "DeepSeek",
		"mistral":      "Mistral AI",
		"cohere":       "Cohere",
		"groq":         "Groq",
		"together_ai":  "Together AI",
		"fireworks_ai": "Fireworks AI",
	}

	geminiTitleTokens = map[string]bool{
		"pro":     true,
		"flash":   true,
		"lite":    true,
		"preview": true,
		"exp":     true,
		"ultra":   true,
		"nano":    true,
	}

	claudeTitleTokens = map[string]bool{
		"sonnet": true,
		"opus":   true,
		"haiku":  true,
	}
)

// ModelIdentityConfig configures out-of-sandbox [RUNTIME MODEL IDENTITY] resolution.
type ModelIdentityConfig struct {
	BaseURL         string
	APIKey          string
	ConfiguredModel string
	HTTPClient      *http.Client
	Now             func() time.Time
}

// ModelIdentityResolver probes a LiteLLM gateway's /model/info endpoint and
// caches the resolved backing model for [RUNTIME MODEL IDENTITY] injection.
type ModelIdentityResolver struct {
	baseURL         string
	apiKey          string
	configuredModel string
	httpClient      *http.Client
	now             func() time.Time

	mu          sync.Mutex
	cachedModel string
	expiresAt   time.Time
	nextProbeAt time.Time
}

// NewModelIdentityResolver builds a resolver for out-of-sandbox AX executors.
func NewModelIdentityResolver(cfg ModelIdentityConfig) *ModelIdentityResolver {
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{
			Timeout: modelInfoProbeTimeout,
			// Proxy: nil prevents HTTP_PROXY from carrying ClusterIP probes off-pod.
			Transport: &http.Transport{
				Proxy: nil,
			},
			// Refuse redirects so bearer tokens never leave the configured gateway.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	apiKey := strings.TrimSpace(cfg.APIKey)
	if apiKey == "" {
		for _, envName := range []string{"LITELLM_API_KEY", "OPENAI_API_KEY"} {
			if v := strings.TrimSpace(os.Getenv(envName)); v != "" {
				apiKey = v
				break
			}
		}
	}
	return &ModelIdentityResolver{
		baseURL:         strings.TrimSpace(cfg.BaseURL),
		apiKey:          sanitizeModelInfoAPIKey(apiKey),
		configuredModel: strings.TrimSpace(cfg.ConfiguredModel),
		httpClient:      client,
		now:             now,
	}
}

// AppendModelIdentity appends a [RUNTIME MODEL IDENTITY] block to prompt when non-empty.
func AppendModelIdentity(prompt, block string) string {
	block = strings.TrimSpace(block)
	if block == "" {
		return prompt
	}
	if strings.TrimSpace(prompt) == "" {
		return block
	}
	return prompt + "\n\n" + block
}

// ResolveBlock returns the rendered [RUNTIME MODEL IDENTITY] block, or "" when unknown.
func (r *ModelIdentityResolver) ResolveBlock(ctx context.Context) string {
	if r == nil {
		return ""
	}
	target := r.probeGatewayModel(ctx)
	if target == "" {
		if _, modelName := splitBackingModel(r.configuredModel); modelName != "" {
			target = r.configuredModel
		}
	}
	return RenderModelIdentity(target)
}

// RenderModelIdentity renders a [RUNTIME MODEL IDENTITY] block from a raw
// "<provider>/<model>" or "<model>" string, or "" if the value is empty or a
// placeholder router alias.
func RenderModelIdentity(rawModel string) string {
	providerKey, modelName := splitBackingModel(rawModel)
	if modelName == "" {
		return ""
	}
	displayModel := formatDisplayModel(modelName)
	modelStr := modelName
	if displayModel != modelName {
		modelStr = modelName + " (" + displayModel + ")"
	}
	if providerKey != "" && !selfHostedProviderKeys[providerKey] {
		prov := providerLabel + providerKey
		if label, ok := knownProviderLabels[providerKey]; ok {
			prov = providerLabel + label + " (" + providerKey + ")"
		}
		return runtimeModelIdentityHeader + "\n" +
			backingModelLabel + modelStr + "\n" +
			prov + "\n" +
			modelIdentityWithProviderInstructions
	}
	return runtimeModelIdentityHeader + "\n" +
		backingModelLabel + modelStr + "\n" +
		modelIdentityWithoutProviderInstructions
}

func (r *ModelIdentityResolver) probeGatewayModel(ctx context.Context) string {
	now := r.now()
	r.mu.Lock()
	if r.cachedModel != "" && now.Before(r.expiresAt) {
		cached := r.cachedModel
		r.mu.Unlock()
		return cached
	}
	if now.Before(r.nextProbeAt) {
		cached := r.cachedModel
		r.mu.Unlock()
		return cached
	}
	r.mu.Unlock()

	infoURL := normalizeModelInfoURL(r.baseURL)
	if infoURL == "" {
		r.clearCacheWithCooldown()
		return ""
	}

	probeCtx, cancel := context.WithTimeout(ctx, modelInfoProbeTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, infoURL, nil)
	if err != nil {
		r.noteProbeFailure()
		return r.currentCachedModel()
	}
	req.Header.Set("Accept", "application/json")
	if r.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+r.apiKey)
	}

	resp, err := r.httpClient.Do(req)
	if err != nil {
		r.noteProbeFailure()
		return r.currentCachedModel()
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		r.noteProbeFailure()
		return r.currentCachedModel()
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, modelInfoMaxResponseBytes+1))
	if err != nil || len(body) > modelInfoMaxResponseBytes {
		r.noteProbeFailure()
		return r.currentCachedModel()
	}

	resolved, ok, parseErr := parseModelInfoResponse(body, r.configuredModel)
	if parseErr != nil {
		r.noteProbeFailure()
		return r.currentCachedModel()
	}
	if !ok {
		r.clearCacheWithCooldown()
		return ""
	}

	r.mu.Lock()
	r.cachedModel = resolved
	r.expiresAt = r.now().Add(modelInfoSuccessCacheTTL)
	r.nextProbeAt = time.Time{}
	r.mu.Unlock()
	return resolved
}

func (r *ModelIdentityResolver) clearCacheWithCooldown() {
	r.mu.Lock()
	r.cachedModel = ""
	r.expiresAt = time.Time{}
	r.nextProbeAt = r.now().Add(modelInfoRetryCooldown)
	r.mu.Unlock()
}

func (r *ModelIdentityResolver) noteProbeFailure() {
	r.mu.Lock()
	r.nextProbeAt = r.now().Add(modelInfoRetryCooldown)
	r.mu.Unlock()
}

func (r *ModelIdentityResolver) currentCachedModel() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cachedModel
}

func sanitizeModelInfoAPIKey(apiKey string) string {
	trimmed := strings.TrimSpace(apiKey)
	if placeholderAPIKeyValues[strings.ToLower(trimmed)] {
		return ""
	}
	return trimmed
}

func normalizeModelInfoURL(baseURL string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if trimmed == "" {
		return ""
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	if strings.HasSuffix(trimmed, modelInfoAPIVersionSuffix) {
		return trimmed + modelInfoSuffix
	}
	return trimmed + modelInfoV1Suffix
}

type liteLLMModelInfoPayload struct {
	Data []liteLLMModelInfoEntry `json:"data"`
}

type liteLLMModelInfoEntry struct {
	ModelName     string `json:"model_name"`
	LitellmParams struct {
		Model string `json:"model"`
	} `json:"litellm_params"`
	ModelInfo struct {
		LitellmProvider string `json:"litellm_provider"`
	} `json:"model_info"`
}

func parseModelInfoResponse(body []byte, configuredModel string) (string, bool, error) {
	var payload liteLLMModelInfoPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", false, err
	}
	candidates := make([]string, 0, len(placeholderModelAliases)+1)
	if cm := strings.ToLower(strings.TrimSpace(configuredModel)); cm != "" {
		candidates = append(candidates, cm)
	}
	for _, alias := range placeholderModelAliases {
		if len(candidates) == 0 || candidates[0] != alias {
			candidates = append(candidates, alias)
		}
	}
	for _, want := range candidates {
		for _, entry := range payload.Data {
			if strings.ToLower(strings.TrimSpace(entry.ModelName)) != want {
				continue
			}
			model := extractEntryModel(entry)
			if _, modelName := splitBackingModel(model); modelName != "" {
				return model, true, nil
			}
		}
	}
	return "", false, nil
}

func extractEntryModel(entry liteLLMModelInfoEntry) string {
	model := strings.TrimSpace(entry.LitellmParams.Model)
	if model == "" {
		return ""
	}
	provider := strings.TrimSpace(entry.ModelInfo.LitellmProvider)
	if provider == "" {
		return model
	}
	if !strings.Contains(model, "/") {
		return provider + "/" + model
	}
	lead, _, _ := strings.Cut(model, "/")
	lead = strings.ToLower(strings.TrimSpace(lead))
	foldedProvider := strings.ToLower(provider)
	alreadyPrefixed := lead == foldedProvider ||
		strings.HasPrefix(foldedProvider, lead+"-") ||
		strings.HasPrefix(lead, foldedProvider+"-")
	if !alreadyPrefixed && (knownProviderLabels[foldedProvider] != "" || selfHostedProviderKeys[foldedProvider]) {
		return provider + "/" + model
	}
	return model
}

func splitBackingModel(raw string) (providerKey, modelName string) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", ""
	}
	if p, m, found := strings.Cut(s, "/"); found {
		providerKey = strings.ToLower(strings.TrimSpace(p))
		modelName = strings.TrimSpace(m)
	} else {
		modelName = s
	}

	switch {
	case providerKey == "publishers":
		providerKey = ""
		modelName = trimModelResourceName(s)
	case providerKey == "projects" || strings.HasPrefix(providerKey, "arn:") || strings.Contains(providerKey, ":"):
		return "", ""
	default:
		modelName = trimModelResourceName(modelName)
	}

	folded := strings.ToLower(modelName)
	if modelName == "" || placeholderModelAliasSet[folded] {
		return "", ""
	}
	return providerKey, modelName
}

func trimModelResourceName(name string) string {
	if strings.HasPrefix(name, "projects/") {
		segments := strings.Split(name, "/")
		if len(segments) < resourcePathMinSegments || segments[resourcePathLocationsIndex] != "locations" || segments[len(segments)-1] == "" {
			return ""
		}
		return segments[len(segments)-1]
	}
	if strings.HasPrefix(name, "publishers/") {
		segments := strings.Split(name, "/")
		if len(segments) < publisherPathMinSegments || segments[publisherPathModelsIndex] != "models" || segments[len(segments)-1] == "" {
			return ""
		}
		return segments[len(segments)-1]
	}
	segments := strings.Split(name, "/")
	for idx, segment := range segments {
		if !strings.HasPrefix(segment, "arn:") {
			continue
		}
		arn := strings.Join(segments[idx:], "/")
		fields := strings.SplitN(arn, ":", arnFieldCount)
		if len(fields) < arnFieldCount || fields[arnFieldCount-1] == "" {
			return ""
		}
		resource := fields[arnFieldCount-1]
		if i := strings.LastIndex(resource, "/"); i >= 0 {
			return resource[i+1:]
		}
		if i := strings.LastIndex(resource, ":"); i >= 0 {
			return resource[i+1:]
		}
		return resource
	}
	return name
}

func isShortVersionToken(tok string) bool {
	if len(tok) == 0 || len(tok) > shortVersionMaxDigits {
		return false
	}
	for i := 0; i < len(tok); i++ {
		if tok[i] < '0' || tok[i] > '9' {
			return false
		}
	}
	return true
}

func formatDisplayModel(modelID string) string {
	lower := strings.ToLower(modelID)
	type displayFamily struct {
		prefix      string
		word        string
		title       string
		titleTokens map[string]bool
	}
	families := []displayFamily{
		{prefix: "gemini-", word: "gemini", title: "Gemini", titleTokens: geminiTitleTokens},
		{prefix: "claude-", word: "claude", title: "Claude", titleTokens: claudeTitleTokens},
	}
	for _, fam := range families {
		if !strings.HasPrefix(lower, fam.prefix) {
			continue
		}
		tokens := strings.Split(modelID, "-")
		parts := make([]string, 0, len(tokens))
		for idx, tok := range tokens {
			tLow := strings.ToLower(tok)
			rendered := tok
			switch {
			case tLow == fam.word:
				rendered = fam.title
			case fam.titleTokens[tLow]:
				rendered = strings.ToUpper(tLow[:1]) + tLow[1:]
			}
			if idx > 0 && isShortVersionToken(tokens[idx-1]) && isShortVersionToken(tok) {
				parts[len(parts)-1] = parts[len(parts)-1] + "." + rendered
			} else {
				parts = append(parts, rendered)
			}
		}
		return strings.Join(parts, " ")
	}
	if strings.HasPrefix(lower, "gpt-") {
		return "GPT-" + modelID[len("gpt-"):]
	}
	return modelID
}
