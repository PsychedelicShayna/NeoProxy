package openaiwire

import (
	"encoding/json"
	"net/http"
	"strings"

	awsauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/aws"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexwire"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/jsjson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/tidwall/gjson"
)

// AzureAPI is the catalog API of NeoPi's azure rows.
const AzureAPI = "azure-openai-responses"

// DefaultAzureAPIVersion is DEFAULT_AZURE_API_VERSION: the api-version an
// account that names none sends.
const DefaultAzureAPIVersion = "v1"

// AzureEndpoint is where one Azure account's requests go: NeoPi's resolved
// base URL (azureBaseUrl, else the resource's address), the api-version and
// the model-to-deployment map (AZURE_OPENAI_DEPLOYMENT_NAME_MAP).
type AzureEndpoint struct {
	BaseURL     string
	APIVersion  string
	Deployments map[string]string
}

// AzureResourceBaseURL is the address resolveAzureConfig builds from an
// Azure OpenAI resource name.
func AzureResourceBaseURL(resource string) string {
	return "https://" + resource + ".openai.azure.com/openai/v1"
}

// ParseAzureDeploymentMap is parseAzureDeploymentNameMap: comma-separated
// model=deployment pairs, split on the first `=`, both sides trimmed;
// entries missing either side are skipped and a later duplicate wins.
func ParseAzureDeploymentMap(value string) map[string]string {
	out := map[string]string{}
	for _, entry := range strings.Split(value, ",") {
		model, deployment, ok := strings.Cut(strings.TrimSpace(entry), "=")
		if model, deployment = strings.TrimSpace(model), strings.TrimSpace(deployment); !ok || model == "" || deployment == "" {
			continue
		}
		out[model] = deployment
	}
	return out
}

// ShapeAzureResponses builds the request NeoPi's streamAzureOpenAIResponses
// sends: the AzureOpenAI SDK's `api-key` header (never a bearer), the
// api-version as a query parameter on the unscoped `/responses` path, and
// buildParams' body addressed to the model's deployment.
func ShapeAzureResponses(model *registry.NeoPiModel, ctx Context, opts Options, apiKey string, endpoint AzureEndpoint) *Request {
	version := endpoint.APIVersion
	if version == "" {
		version = DefaultAzureAPIVersion
	}
	header := http.Header{}
	header.Set("Content-Type", "application/json")
	header.Set("Accept", "text/event-stream")
	header.Set("api-key", apiKey)
	header.Set("User-Agent", NeoPiUserAgent)
	if timeout := firstEventTimeoutHeader(model.Compat); timeout != "" {
		header.Set("X-Stainless-Timeout", timeout)
	}
	deployment := endpoint.Deployments[model.ID]
	if deployment == "" {
		deployment = model.ID
	}
	url := strings.TrimRight(endpoint.BaseURL, "/") + "/responses?api-version=" + awsauth.EncodeURIComponent(version)
	return &Request{URL: url, Header: header, Body: BuildAzureResponses(model, ctx, opts, deployment)}
}

// BuildAzureResponses is azure-openai-responses buildParams for a downstream
// turn. Unlike the generic Responses body it carries system prompts as
// leading input messages, sends every function tool non-strict, and has no
// instructions, retention, session, verbosity or extra-body fields.
func BuildAzureResponses(model *registry.NeoPiModel, ctx Context, opts Options, deployment string) json.RawMessage {
	compat := model.Compat
	input := omitUnsupportedImages(ctx.Input, model, ctx.NativeUserHistory)
	input = buildInput(input, compat, ctx.ReconstructAssistantHistory, reasoningReplay{})
	if len(ctx.SystemPrompts) > 0 {
		role := "system"
		if model.Reasoning && compat.SupportsDeveloperRole {
			role = "developer"
		}
		system := make([]json.RawMessage, 0, len(ctx.SystemPrompts)+len(input))
		for _, prompt := range ctx.SystemPrompts {
			system = append(system, jsjson.Object(
				jsjson.Field{Name: "role", Value: jsjson.Marshal(role)},
				jsjson.Field{Name: "content", Value: jsjson.Marshal(prompt)},
			))
		}
		input = append(system, input...)
	}
	params := object{{Name: "model", Value: jsjson.Marshal(deployment)}, {Name: "input", Value: jsjson.Marshal(input)},
		{Name: "stream", Value: jsjson.Marshal(true)}, {Name: "prompt_cache_key"}, {Name: "store", Value: jsjson.Marshal(false)}}
	if key := codexwire.NormalizePromptCacheKey(opts.SessionID); key != "" {
		params.set("prompt_cache_key", jsjson.Marshal(key))
	}
	if maxTokens, ok := azureOutputTokens(model, opts.MaxTokens); ok {
		params.set("max_output_tokens", jsjson.Marshal(maxTokens))
	}
	if compat.SupportsSamplingParams {
		if opts.Temperature != nil {
			params.set("temperature", jsjson.Marshal(*opts.Temperature))
		}
		if opts.TopP != nil {
			params.set("top_p", jsjson.Marshal(*opts.TopP))
		}
	}
	if shouldSendServiceTier(opts.ServiceTier, model.Provider) {
		params.set("service_tier", jsjson.Marshal(opts.ServiceTier))
	}
	if len(opts.Include) > 0 {
		params.set("include", jsjson.Marshal(uniqueStrings(opts.Include)))
	}
	if len(ctx.Tools) > 0 {
		tools, emitted := azureTools(ctx.Tools, compat)
		if len(tools) > 0 {
			params.set("tools", jsjson.Marshal(tools))
			if choice := azureToolChoice(opts.ToolChoice, emitted); choice != nil {
				params.set("tool_choice", choice)
			}
		}
	}
	// applyResponsesReasoningParams: the catalog compat decides the encrypted
	// include, from the caller's tool choice, with no effort mapping beyond it.
	reasoningOpts := opts
	reasoningOpts.IncludeEncryptedReasoning = nil
	applyReasoning(&params, resolveReasoningPolicy(model, reasoningOpts, opts.ToolChoice, len(ctx.Tools) > 0), reasoningSummary(model, opts), func(effort string) string {
		return effort
	})
	return params.bytes()
}

// azureOutputTokens is applyCommonResponsesSamplingParams' max_output_tokens:
// the requested budget under the model's limit and the provider clamp.
func azureOutputTokens(model *registry.NeoPiModel, requested *float64) (float64, bool) {
	if requested == nil || *requested == 0 || model.OmitMaxOutputTokens {
		return 0, false
	}
	value := *requested
	if model.MaxTokens > 0 {
		value = min(value, float64(model.MaxTokens))
	}
	clamp := float64(openAIMaxOutputTokens)
	if model.Compat.ClampOutputToModelMax && model.MaxTokens > 0 {
		clamp = float64(model.MaxTokens)
	}
	return min(value, clamp), true
}

// azureTools is buildParams' tool serialization: function tools only, each
// with the Responses-sanitized wire schema and strict:false.
func azureTools(tools []json.RawMessage, compat *registry.NeoPiCompat) ([]json.RawMessage, map[string]bool) {
	out := make([]json.RawMessage, 0, len(tools))
	emitted := map[string]bool{}
	for _, raw := range tools {
		tool := gjson.ParseBytes(raw)
		if tool.Get("type").String() != "function" {
			continue
		}
		name := tool.Get("name").String()
		parameters, _ := codexwire.ToolParametersSchema(tool.Get("parameters"), false, compat.RejectRootObjectUnion)
		out = append(out, jsjson.Object(
			jsjson.Field{Name: "type", Value: jsjson.Marshal("function")},
			jsjson.Field{Name: "name", Value: jsjson.Marshal(name)},
			jsjson.Field{Name: "description", Value: jsjson.Marshal(tool.Get("description").String())},
			jsjson.Field{Name: "parameters", Value: parameters},
			jsjson.Field{Name: "strict", Value: jsjson.Marshal(false)},
		))
		emitted[name] = true
	}
	return out, emitted
}

// azureToolChoice is mapToOpenAIResponsesToolChoice kept only when it names
// a mode or a function the request carries.
func azureToolChoice(choice json.RawMessage, emitted map[string]bool) json.RawMessage {
	if choice == nil {
		return nil
	}
	parsed := gjson.ParseBytes(choice)
	if parsed.Type == gjson.String {
		return jsjson.Marshal(parsed.String())
	}
	if parsed.Get("type").String() != "function" || !emitted[parsed.Get("name").String()] {
		return nil
	}
	return jsjson.Object(
		jsjson.Field{Name: "type", Value: jsjson.Marshal("function")},
		jsjson.Field{Name: "name", Value: jsjson.Marshal(parsed.Get("name").String())},
	)
}
