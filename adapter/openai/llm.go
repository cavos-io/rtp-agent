package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cavos-io/rtp-agent/core/llm"
	"github.com/cavos-io/rtp-agent/library/logger"
	"github.com/cavos-io/rtp-agent/library/telemetry"
	"github.com/sashabaranov/go-openai"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const defaultOpenAILLMModel = "gpt-4.1"
const defaultAzureOpenAILLMModel = "gpt-4o"
const defaultOVHCloudOpenAILLMModel = "gpt-oss-120b"
const defaultDeepSeekOpenAILLMModel = "deepseek-chat"
const defaultFireworksOpenAILLMModel = "accounts/fireworks/models/llama-v3p3-70b-instruct"
const defaultPerplexityOpenAILLMModel = "llama-3.1-sonar-small-128k-chat"
const defaultTogetherOpenAILLMModel = "meta-llama/Meta-Llama-3.1-8B-Instruct-Turbo"
const defaultTelnyxOpenAILLMModel = "meta-llama/Meta-Llama-3.1-70B-Instruct"
const defaultNebiusOpenAILLMModel = "meta-llama/Meta-Llama-3.1-70B-Instruct"
const defaultOllamaOpenAILLMModel = "llama3.1"
const defaultCometAPIOpenAILLMModel = "gpt-5-chat-latest"
const defaultOctoAIOpenAILLMModel = "llama-2-13b-chat"
const defaultSambaNovaOpenAILLMModel = "DeepSeek-R1-0528"
const defaultCerebrasOpenAILLMModel = "llama-4-scout-17b-16e-instruct"
const defaultXAIOpenAILLMModel = "grok-3-fast"
const openAIAPIKeyRequiredMessage = "OpenAI API key is required, either as argument or set OPENAI_API_KEY environment variable"

const (
	azureOpenAIEndpointEnv = "AZURE_OPENAI_ENDPOINT"
	azureOpenAIAPIKeyEnv   = "AZURE_OPENAI_API_KEY"
	azureOpenAIADTokenEnv  = "AZURE_OPENAI_AD_TOKEN"
	openAIAPIVersionEnv    = "OPENAI_API_VERSION"
	openAIOrgIDEnv         = "OPENAI_ORG_ID"
	openAIProjectIDEnv     = "OPENAI_PROJECT_ID"
	openRouterAPIKeyEnv    = "OPENROUTER_API_KEY"
	deepSeekAPIKeyEnv      = "DEEPSEEK_API_KEY"
	fireworksAPIKeyEnv     = "FIREWORKS_API_KEY"
	perplexityAPIKeyEnv    = "PERPLEXITY_API_KEY"
	togetherAPIKeyEnv      = "TOGETHER_API_KEY"
	telnyxAPIKeyEnv        = "TELNYX_API_KEY"
	nebiusAPIKeyEnv        = "NEBIUS_API_KEY"
	lettaAPIKeyEnv         = "LETTA_API_KEY"
	cometAPIKeyEnv         = "COMETAPI_API_KEY"
	octoAIAPIKeyEnv        = "OCTOAI_TOKEN"
	sambaNovaAPIKeyEnv     = "SAMBANOVA_API_KEY"
	cerebrasAPIKeyEnv      = "CEREBRAS_API_KEY"
	xAIAPIKeyEnv           = "XAI_API_KEY"
)

const defaultOpenRouterLLMURL = "https://openrouter.ai/api/v1"
const defaultDeepSeekOpenAIBaseURL = "https://api.deepseek.com/v1"
const defaultFireworksOpenAIBaseURL = "https://api.fireworks.ai/inference/v1"
const defaultPerplexityOpenAIBaseURL = "https://api.perplexity.ai"
const defaultTogetherOpenAIBaseURL = "https://api.together.xyz/v1"
const defaultTelnyxOpenAIBaseURL = "https://api.telnyx.com/v2/ai"
const defaultNebiusOpenAIBaseURL = "https://api.studio.nebius.com/v1/"
const defaultLettaOpenAIBaseURL = "https://api.letta.com/v1/chat/completions"
const defaultOllamaOpenAIBaseURL = "http://localhost:11434/v1"
const defaultCometAPIOpenAIBaseURL = "https://api.cometapi.com/v1/"
const defaultOctoAIOpenAIBaseURL = "https://text.octoai.run/v1"
const defaultSambaNovaOpenAIBaseURL = "https://api.sambanova.ai/v1"
const defaultCerebrasOpenAIBaseURL = "https://api.cerebras.ai/v1"
const defaultXAIOpenAIBaseURL = "https://api.x.ai/v1"

type LLM struct {
	client               *openai.Client
	clientConfig         openai.ClientConfig
	model                string
	baseURL              string
	httpClient           openai.HTTPDoer
	extraParams          map[string]any
	parallelToolCalls    bool
	parallelToolCallsSet bool
	toolChoice           llm.ToolChoice
	defaultReasoning     bool
	strictToolSchema     bool
	defaultConnect       *llm.APIConnectOptions
	extraHeaders         map[string]string
	extraQuery           map[string]string
	extraBody            map[string]any
	azureADTokenProvider func(context.Context) (string, error)
	reasoningObjectSet   bool
	mu                   sync.Mutex
	closed               bool
	streams              map[*openaiStream]struct{}
	lazyStreams          map[*openaiLazyStream]struct{}
	nextRequestID        uint64
	requestCancels       map[uint64]context.CancelFunc
}

type LLMOption func(*LLM)

type openRouterLLMOptions struct {
	siteURL        string
	appName        string
	fallbackModels []string
	provider       map[string]any
	plugins        []map[string]any
	llmOptions     []LLMOption
}

type OpenRouterLLMOption func(*openRouterLLMOptions)

func WithOpenRouterSiteURL(siteURL string) OpenRouterLLMOption {
	return func(o *openRouterLLMOptions) {
		o.siteURL = siteURL
	}
}

func WithOpenRouterAppName(appName string) OpenRouterLLMOption {
	return func(o *openRouterLLMOptions) {
		o.appName = appName
	}
}

func WithOpenRouterFallbackModels(models []string) OpenRouterLLMOption {
	return func(o *openRouterLLMOptions) {
		o.fallbackModels = append([]string(nil), models...)
	}
}

func WithOpenRouterProvider(provider map[string]any) OpenRouterLLMOption {
	return func(o *openRouterLLMOptions) {
		o.provider = cloneOpenAIAnyMap(provider)
	}
}

func WithOpenRouterPlugins(plugins []map[string]any) OpenRouterLLMOption {
	return func(o *openRouterLLMOptions) {
		o.plugins = cloneOpenAIAnyMapSlice(plugins)
	}
}

func WithOpenRouterLLMOptions(opts ...LLMOption) OpenRouterLLMOption {
	return func(o *openRouterLLMOptions) {
		o.llmOptions = append(o.llmOptions, opts...)
	}
}

func WithOpenAILLMTemperature(temperature float64) LLMOption {
	return func(l *LLM) {
		if l.extraParams == nil {
			l.extraParams = map[string]any{}
		}
		l.extraParams["temperature"] = temperature
	}
}

func WithOpenAILLMTopP(topP float64) LLMOption {
	return func(l *LLM) {
		if l.extraParams == nil {
			l.extraParams = map[string]any{}
		}
		l.extraParams["top_p"] = topP
	}
}

func WithOpenAILLMMaxCompletionTokens(maxCompletionTokens int) LLMOption {
	return func(l *LLM) {
		if l.extraParams == nil {
			l.extraParams = map[string]any{}
		}
		l.extraParams["max_completion_tokens"] = maxCompletionTokens
	}
}

func WithOpenAILLMStore(store bool) LLMOption {
	return func(l *LLM) {
		if l.extraParams == nil {
			l.extraParams = map[string]any{}
		}
		l.extraParams["store"] = store
	}
}

func WithOpenAILLMServiceTier(serviceTier string) LLMOption {
	return func(l *LLM) {
		if l.extraParams == nil {
			l.extraParams = map[string]any{}
		}
		l.extraParams["service_tier"] = serviceTier
	}
}

func WithOpenAILLMSafetyIdentifier(safetyIdentifier string) LLMOption {
	return func(l *LLM) {
		if l.extraParams == nil {
			l.extraParams = map[string]any{}
		}
		l.extraParams["safety_identifier"] = safetyIdentifier
	}
}

func WithOpenAILLMPromptCacheKey(promptCacheKey string) LLMOption {
	return func(l *LLM) {
		if l.extraBody == nil {
			l.extraBody = map[string]any{}
		}
		l.extraBody["prompt_cache_key"] = promptCacheKey
	}
}

func WithOpenAILLMPromptCacheRetention(promptCacheRetention string) LLMOption {
	return func(l *LLM) {
		if l.extraBody == nil {
			l.extraBody = map[string]any{}
		}
		l.extraBody["prompt_cache_retention"] = promptCacheRetention
	}
}

func WithOpenAILLMUser(user string) LLMOption {
	return func(l *LLM) {
		if l.extraParams == nil {
			l.extraParams = map[string]any{}
		}
		l.extraParams["user"] = user
	}
}

func WithOpenAILLMOrganization(organization string) LLMOption {
	return withOpenAILLMExtraHeader("OpenAI-Organization", organization)
}

func WithOpenAILLMProject(project string) LLMOption {
	return withOpenAILLMExtraHeader("OpenAI-Project", project)
}

func WithOpenAILLMAzureADTokenProvider(provider func(context.Context) (string, error)) LLMOption {
	return func(l *LLM) {
		l.azureADTokenProvider = provider
	}
}

func WithOpenAILLMAzureBaseURL(baseURL string) LLMOption {
	return func(l *LLM) {
		l.baseURL = baseURL
	}
}

func WithOpenAILLMAzureTimeout(timeout time.Duration) LLMOption {
	return WithOpenAILLMTimeout(timeout)
}

func WithOpenAILLMTimeout(timeout time.Duration) LLMOption {
	return func(l *LLM) {
		connectOptions := llm.DefaultAPIConnectOptions()
		if l.defaultConnect != nil {
			connectOptions = *l.defaultConnect
		}
		connectOptions.Timeout = timeout
		l.defaultConnect = &connectOptions
	}
}

func WithOpenAILLMMaxRetries(maxRetries int) LLMOption {
	return func(l *LLM) {
		if maxRetries < 0 {
			return
		}
		connectOptions := llm.DefaultAPIConnectOptions()
		if l.defaultConnect != nil {
			connectOptions = *l.defaultConnect
		}
		connectOptions.MaxRetry = maxRetries
		l.defaultConnect = &connectOptions
	}
}

func withOpenAILLMExtraHeader(key string, value string) LLMOption {
	return func(l *LLM) {
		if l.extraHeaders == nil {
			l.extraHeaders = map[string]string{}
		}
		l.extraHeaders[key] = value
	}
}

func WithOpenAILLMMetadata(metadata map[string]string) LLMOption {
	return func(l *LLM) {
		if l.extraParams == nil {
			l.extraParams = map[string]any{}
		}
		l.extraParams["metadata"] = metadata
	}
}

func WithOpenAILLMVerbosity(verbosity string) LLMOption {
	return func(l *LLM) {
		if l.extraBody == nil {
			l.extraBody = map[string]any{}
		}
		text := map[string]any{}
		if existing, ok := l.extraBody["text"].(map[string]any); ok {
			text = cloneOpenAIAnyMap(existing)
		}
		text["verbosity"] = verbosity
		l.extraBody["text"] = text
	}
}

func WithOpenAILLMReasoning(reasoning map[string]any) LLMOption {
	return func(l *LLM) {
		if l.extraBody == nil {
			l.extraBody = map[string]any{}
		}
		l.extraBody["reasoning"] = cloneOpenAIAnyMap(reasoning)
		l.reasoningObjectSet = true
	}
}

func WithOpenAILLMReasoningEffort(reasoningEffort string) LLMOption {
	return func(l *LLM) {
		if l.extraParams == nil {
			l.extraParams = map[string]any{}
		}
		l.extraParams["reasoning_effort"] = reasoningEffort
	}
}

func WithOpenAILLMExtraParams(params map[string]any) LLMOption {
	return func(l *LLM) {
		if l.extraParams == nil {
			l.extraParams = map[string]any{}
		}
		for key, value := range params {
			if _, exists := l.extraParams[key]; !exists {
				l.extraParams[key] = value
			}
		}
	}
}

func WithOpenAILLMDefaultReasoning(defaultReasoning bool) LLMOption {
	return func(l *LLM) {
		l.defaultReasoning = defaultReasoning
	}
}

func WithOpenAILLMParallelToolCalls(parallelToolCalls bool) LLMOption {
	return func(l *LLM) {
		l.parallelToolCalls = parallelToolCalls
		l.parallelToolCallsSet = true
	}
}

func WithOpenAILLMToolChoice(toolChoice llm.ToolChoice) LLMOption {
	return func(l *LLM) {
		l.toolChoice = toolChoice
	}
}

func WithOpenAILLMStrictToolSchema(strict bool) LLMOption {
	return func(l *LLM) {
		l.strictToolSchema = strict
	}
}

func WithOpenAILLMExtraHeaders(headers map[string]string) LLMOption {
	return func(l *LLM) {
		l.extraHeaders = cloneOpenAIStringMap(headers)
	}
}

func WithOpenAILLMExtraQuery(query map[string]string) LLMOption {
	return func(l *LLM) {
		l.extraQuery = cloneOpenAIStringMap(query)
	}
}

func WithOpenAILLMExtraBody(body map[string]any) LLMOption {
	return func(l *LLM) {
		l.extraBody = mergeOpenAIAnyMap(cloneOpenAIAnyMapDeep(body), l.extraBody)
	}
}

func withOpenAILLMHTTPClient(httpClient openai.HTTPDoer) LLMOption {
	return func(l *LLM) {
		l.httpClient = httpClient
	}
}

func NewLLM(apiKey string, model string, opts ...LLMOption) (*LLM, error) {
	if apiKey == "" {
		apiKey = os.Getenv(openAIAPIKeyEnv)
	}
	if apiKey == "" {
		return nil, fmt.Errorf("%s", openAIAPIKeyRequiredMessage)
	}
	config := openai.DefaultConfig(apiKey)
	config.BaseURL = openAIBaseURLFromEnv()
	return newOpenAILLMWithConfigAndModel(config, model, opts...)
}

func newOpenAILLMWithConfigAndModel(config openai.ClientConfig, model string, opts ...LLMOption) (*LLM, error) {
	if model == "" {
		model = defaultOpenAILLMModel
	}
	provider := &LLM{
		model:            model,
		baseURL:          config.BaseURL,
		defaultReasoning: true,
		strictToolSchema: true,
		streams:          make(map[*openaiStream]struct{}),
	}
	for _, opt := range opts {
		opt(provider)
	}
	applyOpenAIHTTPClient(provider, &config)
	wrapOpenAIExtraHeaders(provider, &config)
	wrapOpenAIExtraQuery(provider, &config)
	wrapOpenAIExtraBody(provider, &config)
	provider.clientConfig = config
	provider.client = openai.NewClientWithConfig(config)
	return provider, nil
}

func NewAzureOpenAILLM(model, azureEndpoint, azureDeployment, apiVersion, apiKey, azureADToken string, opts ...LLMOption) (*LLM, error) {
	if model == "" {
		model = defaultAzureOpenAILLMModel
	}
	defaultConnect := llm.DefaultAPIConnectOptions()
	defaultConnect.MaxRetry = 0
	provider := &LLM{model: model, defaultReasoning: true, strictToolSchema: true, defaultConnect: &defaultConnect}
	for _, opt := range opts {
		opt(provider)
	}
	if azureEndpoint == "" {
		azureEndpoint = os.Getenv(azureOpenAIEndpointEnv)
	}
	if apiVersion == "" {
		apiVersion = os.Getenv(openAIAPIVersionEnv)
	}
	if apiKey == "" {
		apiKey = os.Getenv(azureOpenAIAPIKeyEnv)
	}
	if azureADToken == "" {
		azureADToken = os.Getenv(azureOpenAIADTokenEnv)
	}
	if azureEndpoint == "" && provider.baseURL == "" {
		return nil, fmt.Errorf("%s is required for Azure OpenAI LLM", azureOpenAIEndpointEnv)
	}
	if apiKey == "" && azureADToken == "" && provider.azureADTokenProvider == nil {
		return nil, fmt.Errorf("%s or %s is required for Azure OpenAI LLM", azureOpenAIAPIKeyEnv, azureOpenAIADTokenEnv)
	}
	if azureDeployment == "" {
		azureDeployment = model
	}

	config := openai.DefaultAzureConfig(apiKey, azureEndpoint)
	config.AzureModelMapperFunc = func(string) string {
		return azureDeployment
	}
	if provider.baseURL != "" {
		config.BaseURL = provider.baseURL
	}
	if apiVersion != "" {
		config.APIVersion = apiVersion
	}
	if orgID := os.Getenv(openAIOrgIDEnv); orgID != "" {
		config.OrgID = orgID
	}
	if projectID := os.Getenv(openAIProjectIDEnv); projectID != "" {
		if provider.extraHeaders == nil {
			provider.extraHeaders = map[string]string{}
		}
		if _, ok := provider.extraHeaders["OpenAI-Project"]; !ok {
			provider.extraHeaders["OpenAI-Project"] = projectID
		}
	}
	if provider.httpClient != nil {
		config.HTTPClient = provider.httpClient
	}
	if apiKey == "" && azureADToken != "" {
		config.HTTPClient = &azureADTokenHTTPClient{
			base:  config.HTTPClient,
			token: azureADToken,
		}
	}
	if provider.azureADTokenProvider != nil {
		config.HTTPClient = &azureADTokenProviderHTTPClient{
			base:     config.HTTPClient,
			provider: provider.azureADTokenProvider,
		}
	}
	wrapOpenAIExtraHeaders(provider, &config)
	wrapOpenAIExtraQuery(provider, &config)
	wrapOpenAIExtraBody(provider, &config)
	provider.clientConfig = config
	provider.client = openai.NewClientWithConfig(config)
	provider.baseURL = config.BaseURL
	return provider, nil
}

func NewOVHCloudOpenAILLM(model, apiKey string, opts ...LLMOption) (*LLM, error) {
	if model == "" {
		model = defaultOVHCloudOpenAILLMModel
	}
	if apiKey == "" {
		apiKey = os.Getenv(ovhcloudAPIKeyEnv)
	}
	if apiKey == "" {
		return nil, fmt.Errorf("OVHcloud AI Endpoints API key is required, either as argument or set OVHCLOUD_API_KEY environmental variable")
	}
	return NewOpenAILLMWithBaseURLAndHTTPClient(apiKey, model, defaultOVHCloudOpenAIBaseURL, nil, openAILLMOptionsWithDefaultToolChoiceAuto(opts...)...), nil
}

func NewDeepSeekOpenAILLM(model, apiKey string, opts ...LLMOption) (*LLM, error) {
	if model == "" {
		model = defaultDeepSeekOpenAILLMModel
	}
	if apiKey == "" {
		apiKey = os.Getenv(deepSeekAPIKeyEnv)
	}
	if apiKey == "" {
		return nil, fmt.Errorf("DeepSeek API key is required, either as argument or set DEEPSEEK_API_KEY environmental variable")
	}
	return NewOpenAILLMWithBaseURLAndHTTPClient(apiKey, model, defaultDeepSeekOpenAIBaseURL, nil, openAILLMOptionsWithDefaultToolChoiceAuto(opts...)...), nil
}

func NewFireworksOpenAILLM(model, apiKey string, opts ...LLMOption) (*LLM, error) {
	if model == "" {
		model = defaultFireworksOpenAILLMModel
	}
	if apiKey == "" {
		apiKey = os.Getenv(fireworksAPIKeyEnv)
	}
	if apiKey == "" {
		return nil, fmt.Errorf("fireworks API key is required, either as argument or set FIREWORKS_API_KEY environmental variable")
	}
	return NewOpenAILLMWithBaseURLAndHTTPClient(apiKey, model, defaultFireworksOpenAIBaseURL, nil, openAILLMOptionsWithDefaultToolChoiceAuto(opts...)...), nil
}

func NewPerplexityOpenAILLM(model, apiKey string, opts ...LLMOption) (*LLM, error) {
	if model == "" {
		model = defaultPerplexityOpenAILLMModel
	}
	if apiKey == "" {
		apiKey = os.Getenv(perplexityAPIKeyEnv)
	}
	if apiKey == "" {
		return nil, fmt.Errorf("perplexity AI API key is required, either as argument or set PERPLEXITY_API_KEY environmental variable")
	}
	return NewOpenAILLMWithBaseURLAndHTTPClient(apiKey, model, defaultPerplexityOpenAIBaseURL, nil, openAILLMOptionsWithDefaultToolChoiceAuto(opts...)...), nil
}

func NewTogetherOpenAILLM(model, apiKey string, opts ...LLMOption) (*LLM, error) {
	if model == "" {
		model = defaultTogetherOpenAILLMModel
	}
	if apiKey == "" {
		apiKey = os.Getenv(togetherAPIKeyEnv)
	}
	if apiKey == "" {
		return nil, fmt.Errorf("together AI API key is required, either as argument or set TOGETHER_API_KEY environmental variable")
	}
	return NewOpenAILLMWithBaseURLAndHTTPClient(apiKey, model, defaultTogetherOpenAIBaseURL, nil, openAILLMOptionsWithDefaultToolChoiceAuto(opts...)...), nil
}

func NewTelnyxOpenAILLM(model, apiKey string, opts ...LLMOption) (*LLM, error) {
	if model == "" {
		model = defaultTelnyxOpenAILLMModel
	}
	if apiKey == "" {
		apiKey = os.Getenv(telnyxAPIKeyEnv)
	}
	if apiKey == "" {
		return nil, fmt.Errorf("telnyx AI API key is required, either as argument or set TELNYX_API_KEY environmental variable")
	}
	return NewOpenAILLMWithBaseURLAndHTTPClient(apiKey, model, defaultTelnyxOpenAIBaseURL, nil, openAILLMOptionsWithDefaultToolChoiceAuto(opts...)...), nil
}

func NewNebiusOpenAILLM(model, apiKey string, opts ...LLMOption) (*LLM, error) {
	if model == "" {
		model = defaultNebiusOpenAILLMModel
	}
	if apiKey == "" {
		apiKey = os.Getenv(nebiusAPIKeyEnv)
	}
	if apiKey == "" {
		return nil, fmt.Errorf("nebius API key is required, either as argument or set NEBIUS_API_KEY environmental variable")
	}
	return NewOpenAILLMWithBaseURLAndHTTPClient(apiKey, model, defaultNebiusOpenAIBaseURL, nil, openAILLMOptionsWithDefaultToolChoiceAuto(opts...)...), nil
}

func NewLettaOpenAILLM(agentID, baseURL, apiKey string, opts ...LLMOption) (*LLM, error) {
	if baseURL == "" {
		baseURL = defaultLettaOpenAIBaseURL
	}
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return nil, err
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, fmt.Errorf("invalid URL scheme: %q; must be %q or %q", parsed.Scheme, "http", "https")
	}
	if parsed.Host == "" {
		return nil, fmt.Errorf("URL %q is missing a network location (e.g., domain name)", baseURL)
	}
	if apiKey == "" {
		apiKey = os.Getenv(lettaAPIKeyEnv)
	}
	if apiKey == "" {
		return nil, fmt.Errorf("letta API key is required, either as argument or set LETTA_API_KEY environmental variable")
	}
	sdkBaseURL := strings.TrimSuffix(strings.TrimRight(baseURL, "/"), "/chat/completions")
	return NewOpenAILLMWithBaseURLAndHTTPClient(apiKey, agentID, sdkBaseURL, nil, opts...), nil
}

func NewOllamaOpenAILLM(model string, opts ...LLMOption) *LLM {
	if model == "" {
		model = defaultOllamaOpenAILLMModel
	}
	return NewOpenAILLMWithBaseURLAndHTTPClient("ollama", model, defaultOllamaOpenAIBaseURL, nil, openAILLMOptionsWithDefaultToolChoiceAuto(opts...)...)
}

func NewCometAPIOpenAILLM(model, apiKey string, opts ...LLMOption) (*LLM, error) {
	if model == "" {
		model = defaultCometAPIOpenAILLMModel
	}
	if apiKey == "" {
		apiKey = os.Getenv(cometAPIKeyEnv)
	}
	if apiKey == "" {
		return nil, fmt.Errorf("CometAPI API key is required, either as argument or set COMETAPI_API_KEY environmental variable")
	}
	return NewOpenAILLMWithBaseURLAndHTTPClient(apiKey, model, defaultCometAPIOpenAIBaseURL, nil, openAILLMOptionsWithDefaultToolChoiceAuto(opts...)...), nil
}

func NewOctoAIOpenAILLM(model, apiKey string, opts ...LLMOption) (*LLM, error) {
	if model == "" {
		model = defaultOctoAIOpenAILLMModel
	}
	if apiKey == "" {
		apiKey = os.Getenv(octoAIAPIKeyEnv)
	}
	if apiKey == "" {
		return nil, fmt.Errorf("OctoAI API key is required, either as argument or set OCTOAI_TOKEN environmental variable")
	}
	return NewOpenAILLMWithBaseURLAndHTTPClient(apiKey, model, defaultOctoAIOpenAIBaseURL, nil, openAILLMOptionsWithDefaultToolChoiceAuto(opts...)...), nil
}

func NewSambaNovaOpenAILLM(model, apiKey string, opts ...LLMOption) (*LLM, error) {
	if model == "" {
		model = defaultSambaNovaOpenAILLMModel
	}
	if apiKey == "" {
		apiKey = os.Getenv(sambaNovaAPIKeyEnv)
	}
	if apiKey == "" {
		return nil, fmt.Errorf("SambaNova API key is required, either as argument or set SAMBANOVA_API_KEY environment variable")
	}
	options := []LLMOption{
		WithOpenAILLMToolChoice("auto"),
		WithOpenAILLMStrictToolSchema(false),
	}
	options = append(options, opts...)
	return NewOpenAILLMWithBaseURLAndHTTPClient(apiKey, model, defaultSambaNovaOpenAIBaseURL, nil, options...), nil
}

func NewCerebrasOpenAILLM(model, apiKey string, opts ...LLMOption) (*LLM, error) {
	if model == "" {
		model = defaultCerebrasOpenAILLMModel
	}
	if apiKey == "" {
		apiKey = os.Getenv(cerebrasAPIKeyEnv)
	}
	if apiKey == "" {
		return nil, fmt.Errorf("cerebras API key is required, either as argument or set CEREBRAS_API_KEY environment variable")
	}
	options := []LLMOption{WithOpenAILLMStrictToolSchema(false)}
	options = append(options, opts...)
	return NewOpenAILLMWithBaseURLAndHTTPClient(apiKey, model, defaultCerebrasOpenAIBaseURL, nil, options...), nil
}

func NewXAIOpenAILLM(model, apiKey string, opts ...LLMOption) (*LLM, error) {
	if model == "" {
		model = defaultXAIOpenAILLMModel
	}
	if apiKey == "" {
		apiKey = os.Getenv(xAIAPIKeyEnv)
	}
	if apiKey == "" {
		return nil, fmt.Errorf("XAI API key is required, either as argument or set XAI_API_KEY environmental variable")
	}
	return NewOpenAILLMWithBaseURLAndHTTPClient(apiKey, model, defaultXAIOpenAIBaseURL, nil, openAILLMOptionsWithDefaultToolChoiceAuto(opts...)...), nil
}

func openAILLMOptionsWithDefaultToolChoiceAuto(opts ...LLMOption) []LLMOption {
	options := []LLMOption{WithOpenAILLMToolChoice("auto")}
	return append(options, opts...)
}

func NewOpenRouterLLM(apiKey, model string, opts ...OpenRouterLLMOption) (*LLM, error) {
	return newOpenRouterLLM(apiKey, model, defaultOpenRouterLLMURL, nil, opts...)
}

func NewOpenRouterLLMWithHTTPClient(apiKey, model string, httpClient openai.HTTPDoer, opts ...OpenRouterLLMOption) (*LLM, error) {
	return newOpenRouterLLM(apiKey, model, defaultOpenRouterLLMURL, httpClient, opts...)
}

func newOpenRouterLLM(apiKey, model, baseURL string, httpClient openai.HTTPDoer, opts ...OpenRouterLLMOption) (*LLM, error) {
	if apiKey == "" {
		apiKey = os.Getenv(openRouterAPIKeyEnv)
	}
	if apiKey == "" {
		return nil, fmt.Errorf("%s is required, either as argument or set %s environment variable", openRouterAPIKeyEnv, openRouterAPIKeyEnv)
	}
	if model == "" {
		model = "auto"
	}

	options := &openRouterLLMOptions{}
	for _, opt := range opts {
		opt(options)
	}

	headers := map[string]string{}
	if options.siteURL != "" {
		headers["HTTP-Referer"] = options.siteURL
	}
	if options.appName != "" {
		headers["X-Title"] = options.appName
	}

	body := map[string]any{}
	if len(options.provider) > 0 {
		body["provider"] = cloneOpenAIAnyMap(options.provider)
	}
	if len(options.fallbackModels) > 0 {
		models := make([]string, 0, len(options.fallbackModels)+1)
		models = append(models, model)
		models = append(models, options.fallbackModels...)
		body["models"] = models
	}
	if len(options.plugins) > 0 {
		body["plugins"] = cloneOpenAIAnyMapSlice(options.plugins)
	}

	llmOptions := []LLMOption{
		WithOpenAILLMToolChoice("auto"),
		WithOpenAILLMExtraHeaders(headers),
		WithOpenAILLMExtraBody(body),
	}
	llmOptions = append(llmOptions, options.llmOptions...)
	return NewOpenAILLMWithBaseURLAndHTTPClient(apiKey, model, baseURL, httpClient, llmOptions...), nil
}

type azureADTokenHTTPClient struct {
	base  openai.HTTPDoer
	token string
}

func (c *azureADTokenHTTPClient) Do(req *http.Request) (*http.Response, error) {
	base := c.base
	if base == nil {
		base = http.DefaultClient
	}
	cloned := req.Clone(req.Context())
	cloned.Header.Del(openai.AzureAPIKeyHeader)
	cloned.Header.Set("Authorization", "Bearer "+c.token)
	return base.Do(cloned)
}

type azureADTokenProviderHTTPClient struct {
	base     openai.HTTPDoer
	provider func(context.Context) (string, error)
}

func (c *azureADTokenProviderHTTPClient) Do(req *http.Request) (*http.Response, error) {
	base := c.base
	if base == nil {
		base = http.DefaultClient
	}
	token, err := c.provider(req.Context())
	if err != nil {
		return nil, err
	}
	cloned := req.Clone(req.Context())
	cloned.Header.Del(openai.AzureAPIKeyHeader)
	cloned.Header.Set("Authorization", "Bearer "+token)
	return base.Do(cloned)
}

func NewOpenAILLMWithBaseURL(apiKey string, model string, baseURL string, opts ...LLMOption) *LLM {
	return NewOpenAILLMWithBaseURLAndHTTPClient(apiKey, model, baseURL, nil, opts...)
}

func NewOpenAILLMWithBaseURLAndHTTPClient(apiKey string, model string, baseURL string, httpClient openai.HTTPDoer, opts ...LLMOption) *LLM {
	config := openai.DefaultConfig(apiKey)
	if baseURL != "" {
		config.BaseURL = baseURL
	}
	if httpClient != nil {
		config.HTTPClient = httpClient
	}
	provider := &LLM{
		model:            model,
		baseURL:          config.BaseURL,
		defaultReasoning: true,
		strictToolSchema: true,
	}
	for _, opt := range opts {
		opt(provider)
	}
	applyOpenAIHTTPClient(provider, &config)
	wrapOpenAIExtraHeaders(provider, &config)
	wrapOpenAIExtraQuery(provider, &config)
	wrapOpenAIExtraBody(provider, &config)
	provider.clientConfig = config
	provider.client = openai.NewClientWithConfig(config)
	return provider
}

func applyOpenAIHTTPClient(provider *LLM, config *openai.ClientConfig) {
	if provider.httpClient != nil {
		config.HTTPClient = provider.httpClient
	}
}

func wrapOpenAIExtraHeaders(provider *LLM, config *openai.ClientConfig) {
	if len(provider.extraHeaders) > 0 {
		config.HTTPClient = &extraHeadersHTTPClient{
			base:    config.HTTPClient,
			headers: cloneOpenAIStringMap(provider.extraHeaders),
		}
	}
}

func wrapOpenAIExtraQuery(provider *LLM, config *openai.ClientConfig) {
	if len(provider.extraQuery) > 0 {
		config.HTTPClient = &extraQueryHTTPClient{
			base:  config.HTTPClient,
			query: cloneOpenAIStringMap(provider.extraQuery),
		}
	}
}

func wrapOpenAIExtraBody(provider *LLM, config *openai.ClientConfig) {
	if len(provider.extraBody) > 0 {
		config.HTTPClient = &extraBodyHTTPClient{
			base: config.HTTPClient,
			body: cloneOpenAIAnyMap(provider.extraBody),
		}
	}
}

type extraHeadersHTTPClient struct {
	base    openai.HTTPDoer
	headers map[string]string
}

func (c *extraHeadersHTTPClient) Do(req *http.Request) (*http.Response, error) {
	base := c.base
	if base == nil {
		base = http.DefaultClient
	}
	cloned := req.Clone(req.Context())
	for key, value := range c.headers {
		cloned.Header.Set(key, value)
	}
	return base.Do(cloned)
}

type extraQueryHTTPClient struct {
	base  openai.HTTPDoer
	query map[string]string
}

func (c *extraQueryHTTPClient) Do(req *http.Request) (*http.Response, error) {
	base := c.base
	if base == nil {
		base = http.DefaultClient
	}
	cloned := req.Clone(req.Context())
	query := cloned.URL.Query()
	for key, value := range c.query {
		query.Set(key, value)
	}
	cloned.URL.RawQuery = query.Encode()
	return base.Do(cloned)
}

type extraBodyHTTPClient struct {
	base openai.HTTPDoer
	body map[string]any
}

func (c *extraBodyHTTPClient) Do(req *http.Request) (*http.Response, error) {
	base := c.base
	if base == nil {
		base = http.DefaultClient
	}
	if req.Body == nil {
		return base.Do(req)
	}
	original, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	_ = req.Body.Close()

	payload := map[string]any{}
	if len(original) > 0 {
		if err := json.Unmarshal(original, &payload); err != nil {
			cloned := req.Clone(req.Context())
			cloned.Body = io.NopCloser(bytes.NewReader(original))
			cloned.ContentLength = int64(len(original))
			return base.Do(cloned)
		}
	}
	for key, value := range c.body {
		payload[key] = value
	}
	merged, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	cloned := req.Clone(req.Context())
	cloned.Body = io.NopCloser(bytes.NewReader(merged))
	cloned.ContentLength = int64(len(merged))
	cloned.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(merged)), nil
	}
	return base.Do(cloned)
}

type openAIExtraContentPatch struct {
	Message   map[string]any
	ToolCalls []map[string]any
}

type extraContentHTTPClient struct {
	base    openai.HTTPDoer
	patches []openAIExtraContentPatch
}

func (c *extraContentHTTPClient) Do(req *http.Request) (*http.Response, error) {
	base := c.base
	if base == nil {
		base = http.DefaultClient
	}
	if req.Body == nil || len(c.patches) == 0 {
		return base.Do(req)
	}
	original, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	_ = req.Body.Close()

	payload := map[string]any{}
	if len(original) > 0 {
		if err := json.Unmarshal(original, &payload); err != nil {
			cloned := req.Clone(req.Context())
			cloned.Body = io.NopCloser(bytes.NewReader(original))
			cloned.ContentLength = int64(len(original))
			return base.Do(cloned)
		}
	}
	messages, _ := payload["messages"].([]any)
	for i := 0; i < len(messages) && i < len(c.patches); i++ {
		message, ok := messages[i].(map[string]any)
		if !ok {
			continue
		}
		patch := c.patches[i]
		if len(patch.Message) > 0 {
			message["extra_content"] = patch.Message
		}
		toolCalls, _ := message["tool_calls"].([]any)
		for j := 0; j < len(toolCalls) && j < len(patch.ToolCalls); j++ {
			toolCall, ok := toolCalls[j].(map[string]any)
			if ok && len(patch.ToolCalls[j]) > 0 {
				toolCall["extra_content"] = patch.ToolCalls[j]
			}
		}
	}
	merged, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	cloned := req.Clone(req.Context())
	cloned.Body = io.NopCloser(bytes.NewReader(merged))
	cloned.ContentLength = int64(len(merged))
	cloned.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(merged)), nil
	}
	return base.Do(cloned)
}

func (l *LLM) Model() string {
	return l.model
}

func (l *LLM) Provider() string {
	u, err := url.Parse(l.baseURL)
	if err != nil || u.Host == "" {
		return "openai"
	}
	return u.Host
}

func (l *LLM) Close() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	l.closed = true
	streams := make([]*openaiStream, 0, len(l.streams))
	for stream := range l.streams {
		streams = append(streams, stream)
	}
	l.streams = make(map[*openaiStream]struct{})
	lazyStreams := make([]*openaiLazyStream, 0, len(l.lazyStreams))
	for stream := range l.lazyStreams {
		lazyStreams = append(lazyStreams, stream)
	}
	l.lazyStreams = make(map[*openaiLazyStream]struct{})
	requestCancels := make([]context.CancelFunc, 0, len(l.requestCancels))
	for _, cancel := range l.requestCancels {
		requestCancels = append(requestCancels, cancel)
	}
	l.requestCancels = make(map[uint64]context.CancelFunc)
	l.mu.Unlock()

	for _, cancel := range requestCancels {
		cancel()
	}
	for _, stream := range lazyStreams {
		_ = stream.Close()
	}
	var closeErr error
	for _, stream := range streams {
		if err := stream.Close(); err != nil && closeErr == nil {
			closeErr = err
		}
	}
	return closeErr
}

func (l *LLM) registerStream(stream *openaiStream) bool {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		_ = stream.Close()
		return false
	}
	if l.streams == nil {
		l.streams = make(map[*openaiStream]struct{})
	}
	l.streams[stream] = struct{}{}
	l.mu.Unlock()
	return true
}

func (l *LLM) registerLazyStream(stream *openaiLazyStream) bool {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		_ = stream.Close()
		return false
	}
	if l.lazyStreams == nil {
		l.lazyStreams = make(map[*openaiLazyStream]struct{})
	}
	l.lazyStreams[stream] = struct{}{}
	l.mu.Unlock()
	return true
}

func (l *LLM) registerRequest(cancel context.CancelFunc) (uint64, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return 0, false
	}
	if l.requestCancels == nil {
		l.requestCancels = make(map[uint64]context.CancelFunc)
	}
	l.nextRequestID++
	id := l.nextRequestID
	l.requestCancels[id] = cancel
	return id, true
}

func (l *LLM) unregisterRequest(id uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.requestCancels, id)
}

func (l *LLM) unregisterStream(stream *openaiStream) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.streams, stream)
}

func (l *LLM) unregisterLazyStream(stream *openaiLazyStream) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.lazyStreams, stream)
}

func (l *LLM) Chat(ctx context.Context, chatCtx *llm.ChatContext, opts ...llm.ChatOption) (llm.LLMStream, error) {
	if l.isClosed() {
		return nil, fmt.Errorf("openai llm is closed: %w", io.ErrClosedPipe)
	}
	streamCtx, cancel := context.WithCancel(ctx)
	stream := &openaiLazyStream{
		ctx:      streamCtx,
		cancel:   cancel,
		provider: l,
		chatCtx:  chatCtx,
		opts:     append([]llm.ChatOption(nil), opts...),
	}
	if !l.registerLazyStream(stream) {
		_ = stream.Close()
		return nil, fmt.Errorf("openai llm is closed: %w", io.ErrClosedPipe)
	}
	return stream, nil
}

func (l *LLM) chatEager(ctx context.Context, chatCtx *llm.ChatContext, opts ...llm.ChatOption) (llm.LLMStream, error) {
	if l.isClosed() {
		return nil, fmt.Errorf("openai llm is closed: %w", io.ErrClosedPipe)
	}

	options := &llm.ChatOptions{}
	for _, opt := range opts {
		opt(options)
	}
	if len(options.Tools) > 0 && openAIToolsRequireResponsesAPI(l.model) {
		return nil, llm.NewAPIError(l.model+" does not support function tools on /v1/chat/completions; use the Responses API", nil, false)
	}

	connectOptions, err := l.effectiveConnectOptions(options)
	if err != nil {
		return nil, err
	}
	var cancel context.CancelFunc
	if connectOptions.Timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, connectOptions.Timeout)
	} else {
		ctx, cancel = context.WithCancel(ctx)
	}
	requestID, ok := l.registerRequest(cancel)
	if !ok {
		cancel()
		return nil, fmt.Errorf("openai llm is closed: %w", io.ErrClosedPipe)
	}
	cleanupRequest := func() {
		l.unregisterRequest(requestID)
		cancel()
	}

	effectiveOptions := options
	if len(l.extraParams) > 0 || (l.parallelToolCallsSet && !options.ParallelToolCallsSet) || (l.toolChoice != nil && options.ToolChoice == nil) {
		copied := *options
		if len(l.extraParams) > 0 {
			copied.ExtraParams = mergeOpenAIExtraParams(options.ExtraParams, l.extraParams)
		}
		if l.parallelToolCallsSet && !options.ParallelToolCallsSet {
			copied.ParallelToolCalls = l.parallelToolCalls
			copied.ParallelToolCallsSet = true
		}
		if l.toolChoice != nil && options.ToolChoice == nil {
			copied.ToolChoice = l.toolChoice
		}
		effectiveOptions = &copied
	}

	defaultReasoning := l.defaultReasoning && !l.reasoningObjectSet
	req := buildOpenAIChatCompletionRequestWithReasoningDefaultAndToolSchema(l.model, chatCtx, effectiveOptions, defaultReasoning, l.strictToolSchema)
	client := l.client
	extraContentPatches := openAIChatExtraContentPatches(chatCtx)
	if callClient := l.openAIClientWithCallExtras(effectiveOptions.ExtraParams, extraContentPatches); callClient != nil {
		client = callClient
	}

	var lastErr error
	for attempt := 0; attempt <= connectOptions.MaxRetry; attempt++ {
		attemptCtx, attemptSpan := telemetry.StartSpan(ctx, "llm_request_run", trace.WithAttributes(attribute.Int(telemetry.AttrRetryCount, attempt), attribute.String(telemetry.AttrGenAIRequestModel, l.model), attribute.String(telemetry.AttrGenAIProviderName, telemetry.NormalizeGenAIProvider(l.Provider()))))
		stream, err := client.CreateChatCompletionStream(attemptCtx, req)
		if err == nil {
			l.unregisterRequest(requestID)
			if l.isClosed() {
				stream.Close()
				attemptSpan.End()
				cancel()
				return nil, fmt.Errorf("openai llm is closed: %w", io.ErrClosedPipe)
			}
			wrapped := &openaiStream{
				attemptSpan: attemptSpan,
				stream:      stream,
				cancel:      cancel,
				provider:    l,
			}
			if !l.registerStream(wrapped) {
				attemptSpan.End()
				cancel()
				return nil, fmt.Errorf("openai llm is closed: %w", io.ErrClosedPipe)
			}
			return wrapped, nil
		}
		telemetry.RecordAttemptError(attemptSpan, err)
		attemptSpan.End()
		if l.isClosed() && errors.Is(ctx.Err(), context.Canceled) {
			cleanupRequest()
			return nil, fmt.Errorf("openai llm is closed: %w", io.ErrClosedPipe)
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			cleanupRequest()
			return nil, context.Canceled
		}
		lastErr = mapOpenAIError(err)
		var statusErr *llm.APIStatusError
		if errors.As(lastErr, &statusErr) && statusErr.StatusCode == 499 {
			cleanupRequest()
			return openAIEOFStream{}, nil
		}
		if attempt == connectOptions.MaxRetry || !openAIShouldRetryError(lastErr) {
			cleanupRequest()
			return nil, lastErr
		}
		if err := waitOpenAIRetryInterval(ctx, connectOptions.IntervalForRetry(attempt)); err != nil {
			cleanupRequest()
			return nil, err
		}
	}

	cleanupRequest()
	return nil, lastErr
}

type openAIEOFStream struct{}

func (openAIEOFStream) Next() (*llm.ChatChunk, error) {
	return nil, io.EOF
}

func (openAIEOFStream) Close() error {
	return nil
}

type openaiLazyStream struct {
	ctx      context.Context
	cancel   context.CancelFunc
	provider *LLM
	chatCtx  *llm.ChatContext
	opts     []llm.ChatOption

	startOnce sync.Once
	startErr  error
	stream    llm.LLMStream
	mu        sync.Mutex
	closed    bool
}

func (s *openaiLazyStream) Next() (*llm.ChatChunk, error) {
	if s.isClosed() {
		return nil, io.EOF
	}
	if err := s.ensureStarted(); err != nil {
		return nil, err
	}
	if s.stream == nil {
		return nil, io.EOF
	}
	chunk, err := s.stream.Next()
	if s.isClosed() && err != nil {
		return nil, io.EOF
	}
	if err != nil {
		_ = s.Close()
	}
	return chunk, err
}

func (s *openaiLazyStream) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	cancel := s.cancel
	s.cancel = nil
	stream := s.stream
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if stream != nil {
		err := stream.Close()
		s.unregister()
		return err
	}
	s.unregister()
	return nil
}

func (s *openaiLazyStream) ensureStarted() error {
	s.startOnce.Do(func() {
		if s.isClosed() {
			s.startErr = io.EOF
			return
		}
		stream, err := s.provider.chatEager(s.ctx, s.chatCtx, s.opts...)
		if err != nil {
			if s.isClosed() {
				s.startErr = io.EOF
				s.unregister()
				return
			}
			s.startErr = err
			s.unregister()
			return
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = stream.Close()
			s.startErr = io.EOF
			s.unregister()
			return
		}
		s.stream = stream
		s.mu.Unlock()
		s.unregister()
	})
	return s.startErr
}

func (s *openaiLazyStream) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *openaiLazyStream) unregister() {
	if s.provider != nil {
		s.provider.unregisterLazyStream(s)
	}
}

func (l *LLM) effectiveConnectOptions(options *llm.ChatOptions) (llm.APIConnectOptions, error) {
	if options != nil && options.ConnectOptions != nil {
		return options.EffectiveConnectOptions()
	}
	if l != nil && l.defaultConnect != nil {
		if err := l.defaultConnect.Validate(); err != nil {
			return llm.APIConnectOptions{}, err
		}
		return *l.defaultConnect, nil
	}
	return options.EffectiveConnectOptions()
}

func (l *LLM) isClosed() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closed
}

func mapOpenAIError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return llm.NewAPITimeoutError("")
	}
	var apiErr *openai.APIError
	if errors.As(err, &apiErr) && apiErr.HTTPStatusCode != 0 {
		return llm.CreateAPIErrorFromHTTP(apiErr.Message, apiErr.HTTPStatusCode, "", apiErr)
	}
	if errors.As(err, &apiErr) {
		return llm.NewAPIError(apiErr.Message, apiErr, true)
	}
	var requestErr *openai.RequestError
	if errors.As(err, &requestErr) && requestErr.HTTPStatusCode != 0 {
		message := strings.TrimSpace(string(requestErr.Body))
		return llm.CreateAPIErrorFromHTTP(message, requestErr.HTTPStatusCode, "", message)
	}
	return llm.NewAPIConnectionError(openAIConnectionErrorMessage(err))
}

func openAIConnectionErrorMessage(err error) string {
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		return urlErr.Err.Error()
	}
	return err.Error()
}

func openAIShouldRetryError(err error) bool {
	var apiErr *llm.APIError
	return errors.As(err, &apiErr) && apiErr.Retryable
}

func waitOpenAIRetryInterval(ctx context.Context, interval time.Duration) error {
	if interval <= 0 {
		return nil
	}
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (l *LLM) openAIClientWithCallExtras(params map[string]any, patches []openAIExtraContentPatch) *openai.Client {
	headers := openAIExtraHeaderParams(params)
	query := openAIExtraQueryParams(params)
	body := openAIExtraBodyParams(params)
	if len(headers) == 0 && len(query) == 0 && len(body) == 0 && len(patches) == 0 {
		return nil
	}

	config := l.clientConfig
	if len(headers) > 0 {
		config.HTTPClient = &extraHeadersHTTPClient{
			base:    config.HTTPClient,
			headers: headers,
		}
	}
	if len(query) > 0 {
		config.HTTPClient = &extraQueryHTTPClient{
			base:  config.HTTPClient,
			query: query,
		}
	}
	if len(body) > 0 {
		config.HTTPClient = &extraBodyHTTPClient{
			base: config.HTTPClient,
			body: body,
		}
	}
	if len(patches) > 0 {
		config.HTTPClient = &extraContentHTTPClient{
			base:    config.HTTPClient,
			patches: patches,
		}
	}
	return openai.NewClientWithConfig(config)
}

func mergeOpenAIExtraParams(callParams, providerParams map[string]any) map[string]any {
	merged := make(map[string]any, len(callParams)+len(providerParams))
	for key, value := range callParams {
		merged[key] = value
	}
	for key, value := range providerParams {
		merged[key] = value
	}
	return merged
}

func openAIExtraHeaderParams(params map[string]any) map[string]string {
	if len(params) == 0 {
		return nil
	}
	return cloneOpenAIStringMap(asStringMap(params["extra_headers"]))
}

func openAIExtraQueryParams(params map[string]any) map[string]string {
	if len(params) == 0 {
		return nil
	}
	return cloneOpenAIStringMap(asStringMap(params["extra_query"]))
}

func openAIExtraBodyParams(params map[string]any) map[string]any {
	if len(params) == 0 {
		return nil
	}
	body := map[string]any{}
	if extraBody := asAnyMap(params["extra_body"]); extraBody != nil {
		for key, value := range extraBody {
			body[key] = value
		}
	}
	for _, key := range []string{"prompt_cache_key", "prompt_cache_retention"} {
		if value, ok := params[key]; ok {
			body[key] = value
		}
	}
	if len(body) == 0 {
		return nil
	}
	return body
}

func cloneOpenAIStringMap(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]string, len(src))
	for key, value := range src {
		dst[key] = value
	}
	return dst
}

func cloneOpenAIAnyMap(src map[string]any) map[string]any {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]any, len(src))
	for key, value := range src {
		dst[key] = value
	}
	return dst
}

func cloneOpenAIAnyValue(src any) any {
	switch value := src.(type) {
	case map[string]any:
		return cloneOpenAIAnyMapDeep(value)
	case []any:
		dst := make([]any, len(value))
		for i, item := range value {
			dst[i] = cloneOpenAIAnyValue(item)
		}
		return dst
	case []string:
		return append([]string(nil), value...)
	default:
		return value
	}
}

func cloneOpenAIAnyMapDeep(src map[string]any) map[string]any {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]any, len(src))
	for key, value := range src {
		dst[key] = cloneOpenAIAnyValue(value)
	}
	return dst
}

func mergeOpenAIAnyMap(base map[string]any, override map[string]any) map[string]any {
	if len(base) == 0 {
		return cloneOpenAIAnyMapDeep(override)
	}
	if len(override) == 0 {
		return base
	}
	for key, value := range override {
		if baseMap, ok := base[key].(map[string]any); ok {
			if overrideMap, ok := value.(map[string]any); ok {
				base[key] = mergeOpenAIAnyMap(baseMap, overrideMap)
				continue
			}
		}
		base[key] = cloneOpenAIAnyValue(value)
	}
	return base
}

func cloneOpenAIAnyMapSlice(src []map[string]any) []map[string]any {
	if len(src) == 0 {
		return nil
	}
	dst := make([]map[string]any, 0, len(src))
	for _, item := range src {
		dst = append(dst, cloneOpenAIAnyMap(item))
	}
	return dst
}

func normalizeOpenAIStrictToolSchema(schema map[string]any) map[string]any {
	strict := cloneOpenAIAnyMapDeep(schema)
	ensureOpenAIStrictJSONSchema(strict)
	return strict
}

func ensureOpenAIStrictJSONSchema(schema map[string]any) {
	ensureOpenAIStrictJSONSchemaWithRoot(schema, schema)
}

func ensureOpenAIStrictJSONSchemaWithRoot(schema map[string]any, root map[string]any) {
	if schema == nil {
		return
	}

	normalizeOpenAIStrictDefinitionMap(schema["$defs"], root)
	normalizeOpenAIStrictDefinitionMap(schema["definitions"], root)

	delete(schema, "title")
	delete(schema, "discriminator")

	if schema["type"] == "object" {
		if _, ok := schema["additionalProperties"]; !ok {
			schema["additionalProperties"] = false
		}
		if properties, ok := schema["properties"].(map[string]any); !ok || properties == nil {
			schema["properties"] = map[string]any{}
		}
	}

	if properties, ok := schema["properties"].(map[string]any); ok {
		if len(properties) == 0 {
			delete(schema, "required")
		} else {
			previousRequired := openAIRequiredSet(schema["required"])
			keys := make([]string, 0, len(properties))
			for key := range properties {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			for _, key := range keys {
				propSchema, ok := properties[key].(map[string]any)
				if !ok {
					continue
				}
				ensureOpenAIStrictJSONSchemaWithRoot(propSchema, root)
				if !previousRequired[key] {
					markOpenAISchemaNullable(propSchema)
				}
			}
			schema["required"] = keys
		}
	}

	if items, ok := schema["items"].(map[string]any); ok {
		ensureOpenAIStrictJSONSchemaWithRoot(items, root)
	}
	normalizeOpenAIStrictUnionSchema(schema, root, "anyOf")
	normalizeOpenAIStrictUnionSchema(schema, root, "oneOf")
	if variants, ok := schema["allOf"].([]any); ok {
		if len(variants) == 1 {
			if variantSchema, ok := variants[0].(map[string]any); ok {
				ensureOpenAIStrictJSONSchemaWithRoot(variantSchema, root)
				delete(schema, "allOf")
				for key, value := range variantSchema {
					schema[key] = value
				}
			}
		} else {
			for _, variant := range variants {
				if variantSchema, ok := variant.(map[string]any); ok {
					ensureOpenAIStrictJSONSchemaWithRoot(variantSchema, root)
				}
			}
		}
	}

	if _, ok := schema["default"]; ok {
		delete(schema, "default")
		markOpenAISchemaNullable(schema)
	}

	inlineOpenAIStrictRefSchema(schema, root)
	simplifyOpenAIStrictNullableUnion(schema)
}

func normalizeOpenAIStrictDefinitionMap(value any, root map[string]any) {
	defs, ok := value.(map[string]any)
	if !ok {
		return
	}
	for _, def := range defs {
		if defSchema, ok := def.(map[string]any); ok {
			ensureOpenAIStrictJSONSchemaWithRoot(defSchema, root)
		}
	}
}

func normalizeOpenAIStrictUnionSchema(schema map[string]any, root map[string]any, key string) {
	variants, ok := schema[key].([]any)
	if !ok {
		return
	}
	normalized := make([]any, 0, len(variants))
	for _, variant := range variants {
		variantSchema, ok := variant.(map[string]any)
		if !ok || len(variantSchema) == 0 {
			continue
		}
		ensureOpenAIStrictJSONSchemaWithRoot(variantSchema, root)
		normalized = append(normalized, variantSchema)
	}

	delete(schema, key)
	switch len(normalized) {
	case 0:
		return
	case 1:
		if variantSchema, ok := normalized[0].(map[string]any); ok {
			for variantKey, value := range variantSchema {
				schema[variantKey] = value
			}
		}
	default:
		schema["anyOf"] = normalized
	}
}

func simplifyOpenAIStrictNullableUnion(schema map[string]any) {
	for _, key := range []string{"anyOf", "oneOf"} {
		variants, ok := schema[key].([]any)
		if !ok || len(variants) != 2 {
			continue
		}

		var nonNull map[string]any
		hasNull := false
		for _, variant := range variants {
			variantSchema, ok := variant.(map[string]any)
			if !ok {
				nonNull = nil
				break
			}
			if openAISchemaIsNullType(variantSchema) {
				hasNull = true
				continue
			}
			nonNull = variantSchema
		}
		if nonNull == nil || !hasNull {
			continue
		}

		switch typ := nonNull["type"].(type) {
		case string:
			nonNull["type"] = []any{typ, "null"}
		case []any:
			nonNull["type"] = typ
		default:
			continue
		}
		if enum, ok := nonNull["enum"].([]any); ok {
			nonNull["enum"] = append(enum, nil)
		}
		delete(schema, "anyOf")
		delete(schema, "oneOf")
		for variantKey, value := range nonNull {
			schema[variantKey] = value
		}
		return
	}
}

func openAISchemaIsNullType(schema map[string]any) bool {
	if len(schema) != 1 {
		return false
	}
	return schema["type"] == "null"
}

func inlineOpenAIStrictRefSchema(schema map[string]any, root map[string]any) {
	ref, ok := schema["$ref"].(string)
	if !ok || len(schema) <= 1 {
		return
	}
	resolved, ok := resolveOpenAIStrictRef(root, ref)
	if !ok {
		return
	}
	merged := cloneOpenAIAnyMapDeep(resolved)
	for key, value := range schema {
		merged[key] = value
	}
	delete(merged, "$ref")
	for key := range schema {
		delete(schema, key)
	}
	for key, value := range merged {
		schema[key] = value
	}
	ensureOpenAIStrictJSONSchemaWithRoot(schema, root)
}

func resolveOpenAIStrictRef(root map[string]any, ref string) (map[string]any, bool) {
	if !strings.HasPrefix(ref, "#/") {
		return nil, false
	}
	current := any(root)
	for _, part := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
		part = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
		obj, ok := current.(map[string]any)
		if !ok {
			return nil, false
		}
		current, ok = obj[part]
		if !ok {
			return nil, false
		}
	}
	resolved, ok := current.(map[string]any)
	return resolved, ok
}

func openAIRequiredSet(required any) map[string]bool {
	set := map[string]bool{}
	switch values := required.(type) {
	case []string:
		for _, value := range values {
			set[value] = true
		}
	case []any:
		for _, value := range values {
			if name, ok := value.(string); ok {
				set[name] = true
			}
		}
	}
	return set
}

func markOpenAISchemaNullable(schema map[string]any) {
	if schema == nil {
		return
	}

	switch typ := schema["type"].(type) {
	case string:
		if typ != "null" {
			schema["type"] = []string{typ, "null"}
		}
	case []string:
		if !containsOpenAIString(typ, "null") {
			schema["type"] = append(append([]string(nil), typ...), "null")
		}
	case []any:
		if !containsOpenAIAnyString(typ, "null") {
			schema["type"] = append(append([]any(nil), typ...), "null")
		}
	default:
		_ = markOpenAIUnionSchemaNullable(schema, "anyOf") || markOpenAIUnionSchemaNullable(schema, "oneOf")
	}

	switch enum := schema["enum"].(type) {
	case []any:
		for _, value := range enum {
			if value == nil {
				return
			}
		}
		schema["enum"] = append(append([]any(nil), enum...), nil)
	case []string:
		values := make([]any, 0, len(enum)+1)
		for _, value := range enum {
			values = append(values, value)
		}
		values = append(values, nil)
		schema["enum"] = values
	}
}

func markOpenAIUnionSchemaNullable(schema map[string]any, key string) bool {
	variants, ok := schema[key].([]any)
	if !ok {
		return false
	}
	for _, variant := range variants {
		variantSchema, ok := variant.(map[string]any)
		if ok && openAISchemaIsNullType(variantSchema) {
			return false
		}
	}
	schema[key] = append(append([]any(nil), variants...), map[string]any{"type": "null"})
	return true
}

func containsOpenAIString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func containsOpenAIAnyString(values []any, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func buildOpenAIChatCompletionRequest(model string, chatCtx *llm.ChatContext, options *llm.ChatOptions) openai.ChatCompletionRequest {
	return buildOpenAIChatCompletionRequestWithReasoningDefault(model, chatCtx, options, true)
}

func buildOpenAIChatCompletionRequestWithReasoningDefault(model string, chatCtx *llm.ChatContext, options *llm.ChatOptions, defaultReasoning bool) openai.ChatCompletionRequest {
	return buildOpenAIChatCompletionRequestWithReasoningDefaultAndToolSchema(model, chatCtx, options, defaultReasoning, true)
}

func buildOpenAIChatCompletionRequestWithReasoningDefaultAndToolSchema(model string, chatCtx *llm.ChatContext, options *llm.ChatOptions, defaultReasoning bool, strictToolSchema bool) openai.ChatCompletionRequest {
	messages := buildOpenAIChatMessages(chatCtx)

	tools := make([]openai.Tool, 0, len(options.Tools))
	for _, tool := range options.Tools {
		parameters := llm.ToolParameters(tool)
		if strictToolSchema {
			parameters = normalizeOpenAIStrictToolSchema(parameters)
		}
		params, _ := json.Marshal(parameters)
		tools = append(tools, openai.Tool{
			Type: openai.ToolTypeFunction,
			Function: &openai.FunctionDefinition{
				Name:        tool.Name(),
				Description: tool.Description(),
				Strict:      strictToolSchema,
				Parameters:  json.RawMessage(params),
			},
		})
	}

	req := openai.ChatCompletionRequest{
		Model:    model,
		Messages: messages,
		Tools:    tools,
		Stream:   true,
	}
	applyOpenAIExtraParams(&req, dropUnsupportedOpenAIParams(model, options.ExtraParams, len(options.Tools) > 0))

	if options.ParallelToolCallsSet {
		req.ParallelToolCalls = &options.ParallelToolCalls
	}
	if len(options.Tools) > 0 && options.ToolChoice != nil {
		if toolChoice := buildOpenAIToolChoice(options.ToolChoice); toolChoice != nil {
			req.ToolChoice = toolChoice
		}
	}
	if responseFormat := buildOpenAIResponseFormat(options.ResponseFormat); responseFormat != nil {
		req.ResponseFormat = responseFormat
	}
	if defaultReasoning && req.ReasoningEffort == "" {
		req.ReasoningEffort = defaultOpenAIReasoningEffort(model, len(options.Tools) > 0)
	}
	if len(options.Tools) > 0 && openAIToolsRequireNoReasoning(model) {
		if req.ReasoningEffort != "" && req.ReasoningEffort != "none" {
			logger.Logger.Warnw("overriding reasoning_effort: model only supports none with function tools", nil, "model", model, "reasoning_effort", req.ReasoningEffort)
		}
		req.ReasoningEffort = "none"
	}
	return req
}

func buildOpenAIToolChoice(choice llm.ToolChoice) any {
	switch tc := choice.(type) {
	case string:
		return tc
	case openai.ToolChoice:
		return tc
	case map[string]any:
		if tc["type"] != "function" {
			return nil
		}
		function, ok := tc["function"].(map[string]any)
		if !ok {
			return nil
		}
		name, ok := function["name"].(string)
		if !ok || name == "" {
			return nil
		}
		return openai.ToolChoice{
			Type:     openai.ToolTypeFunction,
			Function: openai.ToolFunction{Name: name},
		}
	default:
		return nil
	}
}

func buildOpenAIResponseFormat(format map[string]any) *openai.ChatCompletionResponseFormat {
	if len(format) == 0 {
		return nil
	}
	formatType, ok := format["type"].(string)
	if !ok || formatType == "" {
		return nil
	}
	responseFormat := &openai.ChatCompletionResponseFormat{
		Type: openai.ChatCompletionResponseFormatType(formatType),
	}
	if formatType != string(openai.ChatCompletionResponseFormatTypeJSONSchema) {
		return responseFormat
	}
	jsonSchema, ok := format["json_schema"].(map[string]any)
	if !ok {
		return responseFormat
	}
	schema := &openai.ChatCompletionResponseFormatJSONSchema{}
	if name, ok := jsonSchema["name"].(string); ok {
		schema.Name = name
	}
	if description, ok := jsonSchema["description"].(string); ok {
		schema.Description = description
	}
	if strict, ok := jsonSchema["strict"].(bool); ok {
		schema.Strict = strict
	}
	if rawSchema, ok := jsonSchema["schema"]; ok {
		if data, err := json.Marshal(rawSchema); err == nil {
			schema.Schema = json.RawMessage(data)
		}
	}
	responseFormat.JSONSchema = schema
	return responseFormat
}

func applyOpenAIExtraParams(req *openai.ChatCompletionRequest, params map[string]any) {
	for key, value := range params {
		switch key {
		case "temperature":
			if v, ok := asFloat32(value); ok {
				req.Temperature = v
			}
		case "top_p":
			if v, ok := asFloat32(value); ok {
				req.TopP = v
			}
		case "presence_penalty":
			if v, ok := asFloat32(value); ok {
				req.PresencePenalty = v
			}
		case "frequency_penalty":
			if v, ok := asFloat32(value); ok {
				req.FrequencyPenalty = v
			}
		case "n":
			if v, ok := asInt(value); ok {
				req.N = v
			}
		case "max_tokens":
			if v, ok := asInt(value); ok {
				req.MaxTokens = v
			}
		case "max_completion_tokens":
			if v, ok := asInt(value); ok {
				req.MaxCompletionTokens = v
			}
		case "logit_bias":
			if v := asIntMap(value); v != nil {
				req.LogitBias = v
			}
		case "logprobs":
			if v, ok := value.(bool); ok {
				req.LogProbs = v
			}
		case "top_logprobs":
			if v, ok := asInt(value); ok {
				req.TopLogProbs = v
			}
		case "reasoning_effort":
			if v, ok := value.(string); ok {
				req.ReasoningEffort = v
			}
		case "metadata":
			if v := asStringMap(value); v != nil {
				req.Metadata = v
			}
		case "seed":
			if v, ok := asInt(value); ok {
				req.Seed = &v
			}
		case "stop":
			if v := asStringSlice(value); v != nil {
				req.Stop = v
			}
		case "user":
			if v, ok := value.(string); ok {
				req.User = v
			}
		case "store":
			if v, ok := value.(bool); ok {
				req.Store = v
			}
		case "stream_options":
			if v := asStreamOptions(value); v != nil {
				req.StreamOptions = v
			}
		case "parallel_tool_calls":
			if v, ok := value.(bool); ok {
				req.ParallelToolCalls = &v
			}
		case "tool_choice":
			if v := buildOpenAIToolChoice(value); v != nil {
				req.ToolChoice = v
			}
		case "response_format":
			if v := asAnyMap(value); v != nil {
				req.ResponseFormat = buildOpenAIResponseFormat(v)
			}
		case "service_tier":
			if v, ok := value.(string); ok {
				req.ServiceTier = openai.ServiceTier(v)
			}
		case "verbosity":
			if v, ok := value.(string); ok {
				req.Verbosity = v
			}
		case "safety_identifier":
			if v, ok := value.(string); ok {
				req.SafetyIdentifier = v
			}
		case "chat_template_kwargs":
			if v, ok := value.(map[string]any); ok {
				req.ChatTemplateKwargs = v
			}
		case "prediction":
			if v := asPrediction(value); v != nil {
				req.Prediction = v
			}
		}
	}
}

var openAIReasoningUnsupportedParams = map[string]struct{}{
	"temperature":       {},
	"top_p":             {},
	"presence_penalty":  {},
	"frequency_penalty": {},
	"logit_bias":        {},
	"logprobs":          {},
	"top_logprobs":      {},
	"n":                 {},
}

var xAIReasoningUnsupportedParams = map[string]struct{}{
	"presence_penalty":  {},
	"frequency_penalty": {},
	"stop":              {},
}

func dropUnsupportedOpenAIParams(model string, params map[string]any, hasTools bool) map[string]any {
	if len(params) == 0 {
		return params
	}
	modelName := model
	if slash := strings.LastIndex(modelName, "/"); slash >= 0 {
		modelName = modelName[slash+1:]
	}
	unsupported := unsupportedOpenAIParamsForModel(modelName)
	if len(unsupported) == 0 && hasTools && !openAIReasoningEffortToolIncompatible(modelName) {
		return params
	}
	if len(unsupported) == 0 && !hasTools {
		if _, ok := params["tool_choice"]; !ok {
			return params
		}
	}
	filtered := make(map[string]any, len(params))
	for key, value := range params {
		if _, drop := unsupported[key]; drop {
			continue
		}
		if key == "tool_choice" && !hasTools {
			continue
		}
		if key == "reasoning_effort" && hasTools && openAIReasoningEffortToolIncompatible(modelName) {
			continue
		}
		filtered[key] = value
	}
	return filtered
}

func unsupportedOpenAIParamsForModel(modelName string) map[string]struct{} {
	for _, prefix := range []string{"o1", "o3", "o4", "gpt-5"} {
		if strings.HasPrefix(modelName, prefix) {
			return openAIReasoningUnsupportedParams
		}
	}
	for _, prefix := range []string{"grok-4-1-fast-reasoning", "grok-4.20-0309-reasoning", "grok-4.20-multi-agent"} {
		if strings.HasPrefix(modelName, prefix) {
			return xAIReasoningUnsupportedParams
		}
	}
	return nil
}

func openAIReasoningEffortToolIncompatible(modelName string) bool {
	for _, prefix := range []string{"gpt-5.2", "gpt-5.4"} {
		if strings.HasPrefix(modelName, prefix) {
			return true
		}
	}
	return false
}

func openAIToolsRequireNoReasoning(model string) bool {
	switch model {
	case "gpt-5.5", "gpt-5.6", "gpt-5.6-luna", "gpt-5.6-sol", "gpt-5.6-terra", "gpt-6-luna", "gpt-6-sol", "gpt-6.1-terra":
		return true
	}
	return false
}

func openAIToolsRequireResponsesAPI(model string) bool {
	switch model {
	case "gpt-6-astra", "gpt-6.1-sol", "gpt-6.2-astra", "gpt-6.2-sol":
		return true
	}
	return false
}

func defaultOpenAIReasoningEffort(model string, hasTools bool) string {
	modelName := model
	if hasTools && openAIReasoningEffortToolIncompatible(modelName) {
		return ""
	}
	switch modelName {
	case "gpt-5.1", "gpt-5.2", "gpt-5.4",
		"gpt-5.5", "gpt-5.6", "gpt-5.6-luna", "gpt-5.6-sol", "gpt-5.6-terra", "gpt-6-luna", "gpt-6-sol", "gpt-6.1-terra":
		return "none"
	case "gpt-5", "gpt-5-mini", "gpt-5-nano", "gpt-5.4-mini":
		return "minimal"
	default:
		return ""
	}
}

func asFloat32(value any) (float32, bool) {
	switch v := value.(type) {
	case float32:
		return v, true
	case float64:
		return float32(v), true
	case int:
		return float32(v), true
	default:
		return 0, false
	}
}

func asInt(value any) (int, bool) {
	switch v := value.(type) {
	case int:
		return v, true
	case int32:
		return int(v), true
	case int64:
		return int(v), true
	case float64:
		return int(v), true
	default:
		return 0, false
	}
}

func asIntMap(value any) map[string]int {
	switch v := value.(type) {
	case map[string]int:
		return v
	case map[string]any:
		out := make(map[string]int, len(v))
		for key, val := range v {
			intVal, ok := asInt(val)
			if !ok {
				return nil
			}
			out[key] = intVal
		}
		return out
	default:
		return nil
	}
}

func asStringMap(value any) map[string]string {
	switch v := value.(type) {
	case map[string]string:
		return v
	case map[string]any:
		out := make(map[string]string, len(v))
		for key, val := range v {
			out[key] = fmt.Sprint(val)
		}
		return out
	default:
		return nil
	}
}

func asAnyMap(value any) map[string]any {
	switch v := value.(type) {
	case map[string]any:
		return v
	default:
		return nil
	}
}

func asStringSlice(value any) []string {
	switch v := value.(type) {
	case string:
		return []string{v}
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			str, ok := item.(string)
			if !ok {
				return nil
			}
			out = append(out, str)
		}
		return out
	default:
		return nil
	}
}

func asStreamOptions(value any) *openai.StreamOptions {
	optionsMap, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	options := &openai.StreamOptions{}
	if includeUsage, ok := optionsMap["include_usage"].(bool); ok {
		options.IncludeUsage = includeUsage
	}
	return options
}

func asPrediction(value any) *openai.Prediction {
	predictionMap, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	prediction := &openai.Prediction{}
	if content, ok := predictionMap["content"].(string); ok {
		prediction.Content = content
	}
	if predictionType, ok := predictionMap["type"].(string); ok {
		prediction.Type = predictionType
	}
	if prediction.Content == "" && prediction.Type == "" {
		return nil
	}
	return prediction
}

func buildOpenAIChatMessages(chatCtx *llm.ChatContext) []openai.ChatCompletionMessage {
	messages := make([]openai.ChatCompletionMessage, 0, len(chatCtx.Items))
	for _, group := range groupOpenAIChatItems(chatCtx.Items) {
		if group.message == nil && len(group.toolCalls) == 0 && len(group.toolOutputs) == 0 {
			continue
		}

		var msg openai.ChatCompletionMessage
		if group.message != nil {
			msg = buildOpenAIChatMessage(group.message)
		} else {
			msg = openai.ChatCompletionMessage{Role: openai.ChatMessageRoleAssistant}
		}
		for _, toolCall := range group.toolCalls {
			msg.ToolCalls = append(msg.ToolCalls, buildOpenAIToolCall(toolCall))
		}
		messages = append(messages, msg)

		for _, toolOutput := range group.toolOutputs {
			messages = append(messages, buildOpenAIToolOutput(toolOutput))
		}
	}
	return messages
}

func openAIChatExtraContentPatches(chatCtx *llm.ChatContext) []openAIExtraContentPatch {
	if chatCtx == nil {
		return nil
	}
	patches := make([]openAIExtraContentPatch, 0)
	hasExtras := false
	for _, group := range groupOpenAIChatItems(chatCtx.Items) {
		if group.message == nil && len(group.toolCalls) == 0 && len(group.toolOutputs) == 0 {
			continue
		}

		patch := openAIExtraContentPatch{}
		if group.message != nil {
			patch.Message = openAIAllowedExtraContent(group.message.Extra)
			hasExtras = hasExtras || len(patch.Message) > 0
		}
		if len(group.toolCalls) > 0 {
			patch.ToolCalls = make([]map[string]any, 0, len(group.toolCalls))
			for _, toolCall := range group.toolCalls {
				toolExtra := openAIAllowedExtraContent(toolCall.Extra)
				hasExtras = hasExtras || len(toolExtra) > 0
				patch.ToolCalls = append(patch.ToolCalls, toolExtra)
			}
		}
		patches = append(patches, patch)
		for range group.toolOutputs {
			patches = append(patches, openAIExtraContentPatch{})
		}
	}
	if !hasExtras {
		return nil
	}
	return patches
}

func openAIAllowedExtraContent(extra map[string]any) map[string]any {
	if len(extra) == 0 {
		return nil
	}
	filtered := make(map[string]any, 3)
	for _, key := range []string{"google", "livekit", "xai"} {
		value, ok := extra[key]
		if ok && openAIExtraContentTruthy(value) {
			filtered[key] = value
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	return filtered
}

func openAIExtraContentTruthy(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return v != ""
	case int:
		return v != 0
	case int32:
		return v != 0
	case int64:
		return v != 0
	case float32:
		return v != 0
	case float64:
		return v != 0
	case []any:
		return len(v) > 0
	case []string:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	case map[string]string:
		return len(v) > 0
	default:
		return true
	}
}

func buildOpenAIChatMessage(msg *llm.ChatMessage) openai.ChatCompletionMessage {
	oaMsg := openai.ChatCompletionMessage{
		Role: string(msg.Role),
	}
	if openAIChatMessageTextOnly(msg) {
		if text := msg.TextContent(); text != "" {
			oaMsg.Content = text
		} else {
			oaMsg.Content = " "
		}
		return oaMsg
	}

	parts := make([]openai.ChatMessagePart, 0, len(msg.Content))
	for _, c := range msg.Content {
		if c.Text != "" {
			parts = append(parts, openai.ChatMessagePart{
				Type: openai.ChatMessagePartTypeText,
				Text: c.Text,
			})
		} else if c.Image != nil {
			imageURL := ""
			if str, ok := c.Image.Image.(string); ok {
				imageURL = str
			}
			if imageURL != "" {
				parts = append(parts, openai.ChatMessagePart{
					Type: openai.ChatMessagePartTypeImageURL,
					ImageURL: &openai.ChatMessageImageURL{
						URL:    imageURL,
						Detail: openai.ImageURLDetail(c.Image.InferenceDetail),
					},
				})
			}
		}
	}
	if len(parts) == 0 {
		oaMsg.Content = " "
		return oaMsg
	}
	oaMsg.MultiContent = parts
	return oaMsg
}

func openAIChatMessageTextOnly(msg *llm.ChatMessage) bool {
	for _, c := range msg.Content {
		if c.Image != nil || c.Audio != nil {
			return false
		}
	}
	return true
}

type openAIChatItemGroup struct {
	message     *llm.ChatMessage
	toolCalls   []*llm.FunctionCall
	toolOutputs []*llm.FunctionCallOutput
}

func groupOpenAIChatItems(items []llm.ChatItem) []*openAIChatItemGroup {
	groups := make([]*openAIChatItemGroup, 0)
	groupsByID := make(map[string]*openAIChatItemGroup)
	toolOutputs := make([]*llm.FunctionCallOutput, 0)

	addToGroup := func(groupID string, item llm.ChatItem) {
		group := groupsByID[groupID]
		if group == nil {
			group = &openAIChatItemGroup{}
			groupsByID[groupID] = group
			groups = append(groups, group)
		}
		group.add(item)
	}

	for _, item := range items {
		switch it := item.(type) {
		case *llm.ChatMessage:
			if it.Role == llm.ChatRoleAssistant {
				addToGroup(openAIGroupID(it.ID, nil), it)
			} else {
				addToGroup(it.ID, it)
			}
		case *llm.FunctionCall:
			addToGroup(openAIGroupID(it.ID, it.GroupID), it)
		case *llm.FunctionCallOutput:
			toolOutputs = append(toolOutputs, it)
		}
	}

	groupsByCallID := make(map[string]*openAIChatItemGroup)
	for _, group := range groups {
		for _, toolCall := range group.toolCalls {
			groupsByCallID[toolCall.CallID] = group
		}
	}
	for _, toolOutput := range toolOutputs {
		if group := groupsByCallID[toolOutput.CallID]; group != nil {
			group.add(toolOutput)
		}
	}
	for _, group := range groups {
		group.removeInvalidToolItems()
	}
	return groups
}

func (g *openAIChatItemGroup) add(item llm.ChatItem) {
	switch it := item.(type) {
	case *llm.ChatMessage:
		g.message = it
	case *llm.FunctionCall:
		g.toolCalls = append(g.toolCalls, it)
	case *llm.FunctionCallOutput:
		g.toolOutputs = append(g.toolOutputs, it)
	}
}

func (g *openAIChatItemGroup) removeInvalidToolItems() {
	if len(g.toolCalls) == len(g.toolOutputs) {
		return
	}

	outputsByCallID := make(map[string]*llm.FunctionCallOutput)
	for _, toolOutput := range g.toolOutputs {
		outputsByCallID[toolOutput.CallID] = toolOutput
	}

	validCalls := make([]*llm.FunctionCall, 0, len(g.toolCalls))
	validOutputs := make([]*llm.FunctionCallOutput, 0, len(g.toolOutputs))
	for _, toolCall := range g.toolCalls {
		if toolOutput := outputsByCallID[toolCall.CallID]; toolOutput != nil {
			validCalls = append(validCalls, toolCall)
			validOutputs = append(validOutputs, toolOutput)
		}
	}

	g.toolCalls = validCalls
	g.toolOutputs = validOutputs
}

func openAIGroupID(itemID string, groupID *string) string {
	if groupID != nil && *groupID != "" {
		return *groupID
	}
	for i, r := range itemID {
		if r == '/' {
			return itemID[:i]
		}
	}
	return itemID
}

func buildOpenAIToolCall(toolCall *llm.FunctionCall) openai.ToolCall {
	return openai.ToolCall{
		ID:   toolCall.CallID,
		Type: openai.ToolTypeFunction,
		Function: openai.FunctionCall{
			Name:      toolCall.Name,
			Arguments: toolCall.Arguments,
		},
	}
}

func buildOpenAIToolOutput(toolOutput *llm.FunctionCallOutput) openai.ChatCompletionMessage {
	content := toolOutput.Output
	if content == "" {
		content = " "
	}
	return openai.ChatCompletionMessage{
		Role:       openai.ChatMessageRoleTool,
		Content:    content,
		ToolCallID: toolOutput.CallID,
	}
}

// TracesRequestAttempts reports that Chat records each provider attempt.
func (*LLM) TracesRequestAttempts() bool { return true }

type openaiStream struct {
	attemptSpan   trace.Span
	stream        *openai.ChatCompletionStream
	cancel        context.CancelFunc
	provider      *LLM
	mu            sync.Mutex
	closed        bool
	pending       []*llm.ChatChunk
	toolCalls     map[int]*openAIStreamToolCallState
	toolCallOrder []int
	thinking      llm.ThinkingTokenFilter
	emitted       bool
}

type openAIStreamToolCallState struct {
	id      string
	typ     string
	name    string
	rawArgs string
	extra   map[string]any
}

func (s *openaiStream) Next() (*llm.ChatChunk, error) {
	if s.isClosed() {
		return nil, io.EOF
	}
	if chunk := s.popPending(); chunk != nil {
		s.markEmitted()
		return chunk, nil
	}
	for {
		resp, err := s.recvOpenAIStreamResponse()
		if err != nil {
			if s.isClosed() {
				return nil, io.EOF
			}
			mappedErr := openAIStreamRecvError(err, !s.hasEmitted())
			if s.attemptSpan != nil && !errors.Is(err, context.Canceled) {
				telemetry.RecordAttemptError(s.attemptSpan, mappedErr)
			}
			_ = s.Close()
			return nil, mappedErr
		}

		if s.attemptSpan != nil && resp.ID != "" {
			s.attemptSpan.SetAttributes(attribute.StringSlice(telemetry.AttrProviderRequestIDs, []string{resp.ID}))
		}
		if len(resp.Choices) == 0 {
			if resp.Usage == nil {
				continue
			}
			s.markEmitted()
			return openAIUsageChunk(resp.ID, resp.Usage, resp.ServiceTier), nil
		}

		chunks := make([]*llm.ChatChunk, 0, len(resp.Choices)+1)
		for _, choice := range resp.Choices {
			if chunk := s.chunkFromOpenAIStreamChoice(resp.ID, choice); chunk != nil {
				chunks = append(chunks, chunk)
			}
		}
		if resp.Usage != nil {
			chunks = append(chunks, openAIUsageChunk(resp.ID, resp.Usage, resp.ServiceTier))
		}
		if len(chunks) == 0 {
			continue
		}
		for _, chunk := range chunks[1:] {
			s.pushPending(chunk)
		}
		s.markEmitted()
		return chunks[0], nil
	}
}

type openAIStreamResponse struct {
	ID          string               `json:"id"`
	Choices     []openAIStreamChoice `json:"choices"`
	Usage       *openai.Usage        `json:"usage,omitempty"`
	ServiceTier string               `json:"service_tier,omitempty"`
}

type openAIStreamChoice struct {
	Index        int                      `json:"index"`
	Delta        *openAIStreamChoiceDelta `json:"delta"`
	FinishReason openai.FinishReason      `json:"finish_reason"`
}

type openAIStreamChoiceDelta struct {
	Content          string                 `json:"content,omitempty"`
	Role             string                 `json:"role,omitempty"`
	FunctionCall     *openai.FunctionCall   `json:"function_call,omitempty"`
	ToolCalls        []openAIStreamToolCall `json:"tool_calls,omitempty"`
	Refusal          string                 `json:"refusal,omitempty"`
	ReasoningContent string                 `json:"reasoning_content,omitempty"`
	ExtraContent     map[string]any         `json:"extra_content,omitempty"`
}

type openAIStreamToolCall struct {
	Index        *int                `json:"index,omitempty"`
	ID           string              `json:"id,omitempty"`
	Type         openai.ToolType     `json:"type"`
	Function     openai.FunctionCall `json:"function"`
	ExtraContent map[string]any      `json:"extra_content,omitempty"`
}

func (s *openaiStream) recvOpenAIStreamResponse() (openAIStreamResponse, error) {
	raw, err := s.stream.RecvRaw()
	if err != nil {
		return openAIStreamResponse{}, err
	}
	var resp openAIStreamResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return openAIStreamResponse{}, err
	}
	return resp, nil
}

func (s *openaiStream) chunkFromOpenAIStreamChoice(id string, choice openAIStreamChoice) *llm.ChatChunk {
	if choice.Delta == nil {
		return nil
	}
	if len(choice.Delta.ToolCalls) > 0 {
		if chunk := s.processOpenAIStreamToolCalls(id, choice); chunk != nil {
			return chunk
		}
	}
	if isOpenAIStreamToolCallFinish(choice) && s.hasOpenAIStreamToolCalls() {
		return s.finishOpenAIStreamToolCalls(id, choice)
	}
	if choice.FinishReason == "" && isEmptyOpenAIStreamChoiceDelta(choice) {
		return nil
	}
	if len(choice.Delta.ToolCalls) > 0 && choice.Delta.Content == "" {
		return nil
	}
	content := choice.Delta.Content
	if content != "" || choice.FinishReason != "" {
		var ok bool
		content, ok = s.thinking.Filter(content, choice.FinishReason != "")
		if !ok {
			return nil
		}
	}
	if content == "" {
		if len(choice.Delta.ExtraContent) == 0 {
			return nil
		}
	}
	return &llm.ChatChunk{
		ID: id,
		Delta: &llm.ChoiceDelta{
			Role:    llm.ChatRoleAssistant,
			Content: content,
			Extra:   choice.Delta.ExtraContent,
		},
	}
}

func (s *openaiStream) popPending() *llm.ChatChunk {
	if len(s.pending) == 0 {
		return nil
	}
	chunk := s.pending[0]
	copy(s.pending, s.pending[1:])
	s.pending[len(s.pending)-1] = nil
	s.pending = s.pending[:len(s.pending)-1]
	return chunk
}

func (s *openaiStream) pushPending(chunk *llm.ChatChunk) {
	if chunk == nil {
		return
	}
	s.pending = append(s.pending, chunk)
}

func (s *openaiStream) markEmitted() {
	s.mu.Lock()
	s.emitted = true
	s.mu.Unlock()
}

func (s *openaiStream) hasEmitted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.emitted
}

func (s *openaiStream) processOpenAIStreamToolCalls(id string, choice openAIStreamChoice) *llm.ChatChunk {
	for _, tc := range choice.Delta.ToolCalls {
		if tc.Function.Name == "" && tc.Function.Arguments == "" {
			continue
		}
		index := 0
		if tc.Index != nil {
			index = *tc.Index
		}
		state := s.openAIStreamToolCallState(index)
		if tc.ID != "" {
			state.id = tc.ID
		}
		if tc.Function.Name != "" {
			state.typ = string(tc.Type)
			if state.typ == "" {
				state.typ = "function"
			}
			state.name = tc.Function.Name
			state.rawArgs += tc.Function.Arguments
		} else if tc.Function.Arguments != "" {
			state.rawArgs += tc.Function.Arguments
		}
		if tc.ExtraContent != nil {
			state.extra = tc.ExtraContent
		}
	}
	if !isOpenAIStreamToolCallFinish(choice) || !s.hasOpenAIStreamToolCalls() {
		return nil
	}
	return s.finishOpenAIStreamToolCalls(id, choice)
}

func (s *openaiStream) openAIStreamToolCallState(index int) *openAIStreamToolCallState {
	if s.toolCalls == nil {
		s.toolCalls = make(map[int]*openAIStreamToolCallState)
	}
	state := s.toolCalls[index]
	if state == nil {
		state = &openAIStreamToolCallState{}
		s.toolCalls[index] = state
		s.toolCallOrder = append(s.toolCallOrder, index)
	}
	return state
}

func (s *openaiStream) hasOpenAIStreamToolCalls() bool {
	return len(s.toolCallOrder) > 0
}

func (s *openaiStream) finishOpenAIStreamToolCalls(id string, choice openAIStreamChoice) *llm.ChatChunk {
	completedChunks := make([]*llm.ChatChunk, 0, len(s.toolCallOrder))
	for _, index := range s.toolCallOrder {
		state := s.toolCalls[index]
		if state == nil {
			continue
		}
		completedChunks = append(completedChunks, s.finishOpenAIStreamToolCall(id, choice, state))
	}
	s.toolCalls = nil
	s.toolCallOrder = nil
	if len(completedChunks) == 0 {
		return nil
	}
	for _, chunk := range completedChunks[1:] {
		s.pushPending(chunk)
	}
	return completedChunks[0]
}

func (s *openaiStream) finishOpenAIStreamToolCall(id string, choice openAIStreamChoice, state *openAIStreamToolCallState) *llm.ChatChunk {
	return &llm.ChatChunk{
		ID: id,
		Delta: &llm.ChoiceDelta{
			Role:    llm.ChatRoleAssistant,
			Content: choice.Delta.Content,
			Extra:   choice.Delta.ExtraContent,
			ToolCalls: []llm.FunctionToolCall{{
				Type:      state.typ,
				Name:      state.name,
				Arguments: state.rawArgs,
				CallID:    state.id,
				Extra:     state.extra,
			}},
		},
	}
}

func isOpenAIStreamToolCallFinish(choice openAIStreamChoice) bool {
	return choice.FinishReason == openai.FinishReasonToolCalls || choice.FinishReason == openai.FinishReasonStop
}

func isEmptyOpenAIStreamChoiceDelta(choice openAIStreamChoice) bool {
	delta := choice.Delta
	if delta == nil {
		return true
	}
	return delta.Role == "" &&
		delta.Content == "" &&
		delta.Refusal == "" &&
		delta.ReasoningContent == "" &&
		delta.FunctionCall == nil &&
		len(delta.ToolCalls) == 0 &&
		len(delta.ExtraContent) == 0
}

func openAIStreamRecvError(err error, retryable bool) error {
	if errors.Is(err, io.EOF) {
		return io.EOF
	}
	var statusErr *llm.APIStatusError
	if errors.As(err, &statusErr) {
		if statusErr.StatusCode == 499 {
			return io.EOF
		}
		return err
	}
	mapped := mapOpenAIError(err)
	if errors.As(mapped, &statusErr) && statusErr.StatusCode == 499 {
		return io.EOF
	}
	if !retryable {
		var apiErr *llm.APIError
		if errors.As(mapped, &apiErr) {
			apiErr.Retryable = false
		}
	}
	return mapped
}

func openAICompletionUsage(usage *openai.Usage, serviceTier string) *llm.CompletionUsage {
	if usage == nil {
		return nil
	}
	result := &llm.CompletionUsage{
		CompletionTokens: usage.CompletionTokens,
		PromptTokens:     usage.PromptTokens,
		TotalTokens:      usage.TotalTokens,
		ServiceTier:      serviceTier,
	}
	if usage.PromptTokensDetails != nil {
		result.PromptCachedTokens = usage.PromptTokensDetails.CachedTokens
	}
	return result
}

func openAIUsageChunk(id string, usage *openai.Usage, serviceTier string) *llm.ChatChunk {
	return &llm.ChatChunk{ID: id, Usage: openAICompletionUsage(usage, serviceTier)}
}

func (s *openaiStream) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	cancel := s.cancel
	s.cancel = nil
	s.mu.Unlock()

	s.stream.Close()
	if s.attemptSpan != nil {
		s.attemptSpan.End()
	}
	if cancel != nil {
		cancel()
	}
	if s.provider != nil {
		s.provider.unregisterStream(s)
	}
	return nil
}

func (s *openaiStream) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// Deprecated: use LLM.
type OpenAILLM = LLM

// Deprecated: use LLMOption.
type OpenAILLMOption = LLMOption

// Deprecated: use NewLLM.
func NewOpenAILLM(apiKey string, model string, opts ...LLMOption) (*LLM, error) {
	return NewLLM(apiKey, model, opts...)
}
