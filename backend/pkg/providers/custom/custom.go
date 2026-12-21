package custom

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"opsagi/pkg/config"
	"opsagi/pkg/providers/pconfig"
	"opsagi/pkg/providers/provider"
	"opsagi/pkg/system"
	"opsagi/pkg/templates"

	"github.com/sirupsen/logrus"
	"github.com/vxcontrol/langchaingo/llms"
	"github.com/vxcontrol/langchaingo/llms/openai"
	"github.com/vxcontrol/langchaingo/llms/streaming"
)

func BuildProviderConfig(cfg *config.Config, configData []byte) (*pconfig.ProviderConfig, error) {
	defaultOptions := []llms.CallOption{
		llms.WithTemperature(1.0),
		llms.WithTopP(1.0),
		llms.WithN(1),
		llms.WithMaxTokens(16384),
	}

	if cfg.LLMServerModel != "" {
		defaultOptions = append(defaultOptions, llms.WithModel(cfg.LLMServerModel))
	}

	providerConfig, err := pconfig.LoadConfigData(configData, defaultOptions)
	if err != nil {
		return nil, err
	}

	return providerConfig, nil
}

func DefaultProviderConfig(cfg *config.Config) (*pconfig.ProviderConfig, error) {
	if cfg.LLMServerConfig == "" {
		return BuildProviderConfig(cfg, []byte(pconfig.EmptyProviderConfigRaw))
	}

	configData, err := os.ReadFile(cfg.LLMServerConfig)
	if err != nil {
		return nil, err
	}

	return BuildProviderConfig(cfg, configData)
}

type customProvider struct {
	llm            *openai.LLM
	fallbackLLM    *openai.LLM
	model          string
	fallbackModel  string
	forcedModel    string
	models         pconfig.ModelsConfig
	providerName   provider.ProviderName
	providerConfig *pconfig.ProviderConfig
	providerPrefix string
}

type customAPI struct {
	apiType openai.APIType
	version string
}

func parseCustomAPI(cfg *config.Config) (customAPI, error) {
	declared := strings.ToLower(strings.TrimSpace(cfg.LLMServerAPIType))
	if declared == "" {
		return customAPI{}, nil
	}

	apiType, known := map[string]openai.APIType{
		"openai":   openai.APITypeOpenAI,
		"azure":    openai.APITypeAzure,
		"azure_ad": openai.APITypeAzureAD,
	}[declared]
	if !known {
		return customAPI{}, fmt.Errorf(
			"unknown LLM_SERVER_API_TYPE %q for provider %q: expected openai, azure or azure_ad",
			cfg.LLMServerAPIType, provider.ProviderCustom,
		)
	}

	return customAPI{apiType: apiType, version: strings.TrimSpace(cfg.LLMServerAPIVersion)}, nil
}

func (a customAPI) clientOptions() []openai.Option {
	if a.apiType == "" {
		return nil
	}

	opts := []openai.Option{openai.WithAPIType(a.apiType)}
	if a.version != "" {
		opts = append(opts, openai.WithAPIVersion(a.version))
	}

	return opts
}

func (a customAPI) isAzure() bool {
	return a.apiType == openai.APITypeAzure || a.apiType == openai.APITypeAzureAD
}

func New(
	cfg *config.Config,
	providerName provider.ProviderName,
	providerConfig *pconfig.ProviderConfig,
	enrich func(pconfig.ModelsConfig) pconfig.ModelsConfig,
) (provider.Provider, error) {
	baseKey := cfg.LLMServerKey
	baseURL := cfg.LLMServerURL
	baseModel := cfg.LLMServerModel
	if baseKey == "" {
		return nil, fmt.Errorf("missing API key for provider %q, set it in the LLM_SERVER_KEY environment variable",
			provider.ProviderCustom)
	}

	httpClient, err := system.GetHTTPClient(cfg)
	if err != nil {
		return nil, err
	}

	opts := []openai.Option{
		openai.WithToken(baseKey),
		openai.WithBaseURL(baseURL),
		// The SDK client governs a single model call, which may legitimately run
		// longer than HTTP_CLIENT_TIMEOUT; see system.WithoutWholeRequestTimeout.
		// The model catalogue below keeps the configured client so its listing
		// stays bounded by HTTP_CLIENT_TIMEOUT.
		openai.WithHTTPClient(system.WithoutWholeRequestTimeout(httpClient)),
	}
	if cfg.LLMServerPreserveReasoning {
		opts = append(opts,
			openai.WithPreserveReasoningContent(),
		)
	}

	api, err := parseCustomAPI(cfg)
	if err != nil {
		return nil, err
	}
	opts = append(opts, api.clientOptions()...)
	client, err := openai.New(append(append([]openai.Option{}, opts...), openai.WithModel(baseModel))...)
	if err != nil {
		return nil, err
	}

	fallbackModel := strings.TrimSpace(cfg.LLMServerFallbackModel)
	var fallbackClient *openai.LLM
	if fallbackModel != "" && fallbackModel != strings.TrimSpace(baseModel) {
		fallbackClient, err = openai.New(append(append([]openai.Option{}, opts...), openai.WithModel(fallbackModel))...)
		if err != nil {
			return nil, fmt.Errorf("failed to build fallback model %q for provider %q: %w",
				fallbackModel, provider.ProviderCustom, err)
		}
	}

	models := pconfig.ModelsConfig{}
	if !api.isAzure() {
		loaded, err := provider.LoadModelsFromHTTP(baseURL, baseKey, httpClient, cfg.LLMServerProvider)
		if err != nil {
			logrus.WithError(err).WithFields(logrus.Fields{
				"provider": providerName,
				"url":      baseURL,
			}).Warn("custom provider could not list its models; model limits and capabilities stay unknown")
		} else {
			models = loaded
		}
	}
	if enrich != nil {
		models = enrich(models)
	}

	return &customProvider{
		llm:            client,
		fallbackLLM:    fallbackClient,
		model:          baseModel,
		fallbackModel:  fallbackModel,
		models:         models,
		providerName:   providerName,
		providerConfig: providerConfig,
		providerPrefix: cfg.LLMServerProvider,
	}, nil
}

func (p *customProvider) Type() provider.ProviderType {
	return provider.ProviderCustom
}

func (p *customProvider) Name() provider.ProviderName {
	return p.providerName
}

func (p *customProvider) GetRawConfig() []byte {
	return p.providerConfig.GetRawConfig()
}

func (p *customProvider) GetProviderConfig() *pconfig.ProviderConfig {
	return p.providerConfig
}

func (p *customProvider) GetPriceInfo(opt pconfig.ProviderOptionsType) *pconfig.PriceInfo {
	return p.providerConfig.GetPriceInfoForType(opt)
}

func (p *customProvider) GetModels() pconfig.ModelsConfig {
	return p.models
}

func (p *customProvider) Model(opt pconfig.ProviderOptionsType) string {
	if p.forcedModel != "" {
		return p.forcedModel
	}

	model := p.model
	opts := llms.CallOptions{Model: &model}
	for _, option := range p.providerConfig.GetOptionsForType(opt) {
		option(&opts)
	}

	return opts.GetModel()
}

func (p *customProvider) ModelWithPrefix(opt pconfig.ProviderOptionsType) string {
	return provider.ApplyModelPrefix(p.Model(opt), p.providerPrefix)
}

func (p *customProvider) Call(
	ctx context.Context,
	opt pconfig.ProviderOptionsType,
	prompt string,
) (string, error) {
	return callWithFallback(ctx, p, opt, func(attempt *customProvider) (string, error) {
		return provider.WrapGenerateFromSinglePrompt(
			ctx, attempt, opt, attempt.llm, prompt,
			attempt.providerConfig.GetOptionsForType(opt)...,
		)
	})
}

func (p *customProvider) CallEx(
	ctx context.Context,
	opt pconfig.ProviderOptionsType,
	chain []llms.MessageContent,
	streamCb streaming.Callback,
) (*llms.ContentResponse, error) {
	return callWithFallback(ctx, p, opt, func(attempt *customProvider) (*llms.ContentResponse, error) {
		return provider.WrapGenerateContent(
			ctx, attempt, opt, attempt.llm.GenerateContent, chain,
			append([]llms.CallOption{
				llms.WithStreamingFunc(streamCb),
			}, attempt.providerConfig.GetOptionsForType(opt)...)...,
		)
	})
}

func (p *customProvider) CallWithTools(
	ctx context.Context,
	opt pconfig.ProviderOptionsType,
	chain []llms.MessageContent,
	tools []llms.Tool,
	streamCb streaming.Callback,
) (*llms.ContentResponse, error) {
	return callWithFallback(ctx, p, opt, func(attempt *customProvider) (*llms.ContentResponse, error) {
		return provider.WrapGenerateContent(
			ctx, attempt, opt, attempt.llm.GenerateContent, chain,
			append([]llms.CallOption{
				llms.WithTools(tools),
				llms.WithStreamingFunc(streamCb),
			}, attempt.providerConfig.GetOptionsForType(opt)...)...,
		)
	})
}

func (p *customProvider) CallWithExtraOptions(
	ctx context.Context,
	opt pconfig.ProviderOptionsType,
	chain []llms.MessageContent,
	tools []llms.Tool,
	streamCb streaming.Callback,
	extra ...llms.CallOption,
) (*llms.ContentResponse, error) {
	return callWithFallback(ctx, p, opt, func(attempt *customProvider) (*llms.ContentResponse, error) {
		options := []llms.CallOption{llms.WithStreamingFunc(streamCb)}
		if len(tools) > 0 {
			options = append(options, llms.WithTools(tools))
		}
		options = append(options, attempt.providerConfig.GetOptionsForType(opt)...)
		options = append(options, extra...)

		return provider.WrapGenerateContent(ctx, attempt, opt, attempt.llm.GenerateContent, chain, options...)
	})
}

// callWithFallback runs a call against the configured primary model and repeats
// it once against the fallback model when the primary fails on its own. A
// canceled or expired context is never a reason to spend another call.
func callWithFallback[T any](
	ctx context.Context,
	p *customProvider,
	opt pconfig.ProviderOptionsType,
	call func(*customProvider) (T, error),
) (T, error) {
	result, err := call(p)
	if !shouldFallback(ctx, err) || !p.shouldTryFallback(ctx, opt) {
		return result, err
	}

	logrus.WithError(err).WithFields(logrus.Fields{
		"provider":       p.providerName,
		"model":          p.Model(opt),
		"fallback_model": p.fallbackModel,
	}).Warn("custom provider call failed; retrying with the fallback model")

	return call(p.withModel(p.fallbackModel, p.fallbackLLM))
}

func (p *customProvider) shouldTryFallback(ctx context.Context, opt pconfig.ProviderOptionsType) bool {
	if p.fallbackLLM == nil || p.fallbackModel == "" || p.Model(opt) == p.fallbackModel {
		return false
	}

	return ctx.Err() == nil
}

func (p *customProvider) withModel(model string, client *openai.LLM) *customProvider {
	attempt := *p
	attempt.llm = client
	attempt.forcedModel = model
	return &attempt
}

func shouldFallback(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}

	return !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}

func (p *customProvider) GetUsage(info map[string]any) pconfig.CallUsage {
	return pconfig.NewCallUsage(info)
}

func (p *customProvider) GetToolCallIDTemplate(ctx context.Context, prompter templates.Prompter) (string, error) {
	return provider.DetermineToolCallIDTemplate(ctx, p, pconfig.OptionsTypeSimple, prompter, "")
}
