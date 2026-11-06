package openaiwire

import (
	"encoding/json"
	"net/http"
	"net/url"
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
	address := strings.TrimRight(endpoint.BaseURL, "/") + "/responses?api-version=" + awsauth.EncodeURIComponent(version)
	model = azureEndpointModel(model, endpoint.BaseURL)
	return &Request{URL: address, Header: header, Body: BuildAzureResponses(model, ctx, opts, deployment)}
}

// azureEndpointModel is modelForAzureEndpoint: computer use the catalog
// inferred (no authored setting) holds only on an HTTPS Azure OpenAI host.
func azureEndpointModel(model *registry.NeoPiModel, baseURL string) *registry.NeoPiModel {
	if model.SupportsComputerUseConfig != nil || !model.SupportsComputerUse {
		return model
	}
	if parsed, err := url.Parse(strings.TrimRight(baseURL, "/")); err == nil && parsed.Scheme == "https" &&
		(strings.HasSuffix(parsed.Hostname(), ".openai.azure.com") || parsed.Hostname() == "models.inference.ai.azure.com") {
		return model
	}
	gated := model.Clone()
	gated.SupportsComputerUse = false
	return gated
}

// BuildAzureResponses is azure-openai-responses buildParams for a downstream
// turn. Unlike the generic Responses body it carries system prompts as
// leading input messages, sends every function tool non-strict, and has no
// instructions, retention, session, verbosity or extra-body fields.
func BuildAzureResponses(model *registry.NeoPiModel, ctx Context, opts Options, deployment string) json.RawMessage {
	compat := model.Compat
	input := omitUnsupportedImages(ctx.Input, model, ctx.NativeUserHistory)
	input = buildInput(input, compat, ctx.ReconstructAssistantHistory, reasoningReplay{}, model.SupportsComputerUse)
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
	applySampling(&params, compat, opts)
	if shouldSendServiceTier(opts.ServiceTier, model.Provider) {
		params.set("service_tier", jsjson.Marshal(opts.ServiceTier))
	}
	if len(opts.Include) > 0 {
		params.set("include", jsjson.Marshal(uniqueStrings(opts.Include)))
	}
	if len(ctx.Tools) > 0 {
		tools, emitted, computer := azureTools(ctx.Tools, compat, model.SupportsComputerUse)
		if len(tools) > 0 {
			params.set("tools", jsjson.Marshal(tools))
			if choice := azureToolChoice(opts.ToolChoice, emitted, computer); choice != nil {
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

// azureTools is buildParams' tool serialization: the gateway's computer tool
// natively for a model with computer use, else as a plain function; function
// tools with the Responses-sanitized wire schema and strict:false; nothing
// else (the gateway forwards no other hosted tool). native reports the
// native computer tool.
func azureTools(tools []json.RawMessage, compat *registry.NeoPiCompat, computerUse bool) (out []json.RawMessage, emitted map[string]bool, native bool) {
	out = make([]json.RawMessage, 0, len(tools))
	emitted = map[string]bool{}
	for _, raw := range tools {
		tool := gjson.ParseBytes(raw)
		name, description, parameters := tool.Get("name").String(), tool.Get("description").String(), tool.Get("parameters")
		switch tool.Get("type").String() {
		case "computer":
			if computerUse {
				out = append(out, jsjson.Object(jsjson.Field{Name: "type", Value: jsjson.Marshal("computer")}))
				native = true
				continue
			}
			// The gateway's computer tool has no description or parameters.
			name, description, parameters = "computer", "", gjson.Parse("{}")
		case "function":
		default:
			continue
		}
		schema, _ := codexwire.ToolParametersSchema(parameters, false, compat.RejectRootObjectUnion)
		out = append(out, jsjson.Object(
			jsjson.Field{Name: "type", Value: jsjson.Marshal("function")},
			jsjson.Field{Name: "name", Value: jsjson.Marshal(name)},
			jsjson.Field{Name: "description", Value: jsjson.Marshal(description)},
			jsjson.Field{Name: "parameters", Value: schema},
			jsjson.Field{Name: "strict", Value: jsjson.Marshal(false)},
		))
		emitted[name] = true
	}
	return out, emitted, native
}

// azureToolChoice is the gateway's tool choice as streamSimple hands it to
// buildParams (mapToolChoice, mapOpenAiToolChoice, then
// mapToOpenAIResponsesToolChoice), kept only when it names a mode or a tool
// the request carries. Choosing another hosted tool, or allowed_tools, is
// "auto"; choosing the computer tool itself names no function and is lost;
// a function choice naming the native computer tool selects it.
func azureToolChoice(choice json.RawMessage, emitted map[string]bool, nativeComputer bool) json.RawMessage {
	if choice == nil {
		return nil
	}
	parsed := gjson.ParseBytes(choice)
	if parsed.Type == gjson.String {
		switch mode := parsed.String(); mode {
		case "auto", "none", "required":
			return jsjson.Marshal(mode)
		}
		return nil
	}
	if !parsed.IsObject() || !parsed.Get("type").Exists() {
		return nil
	}
	switch parsed.Get("type").String() {
	case "function", "custom":
	case "computer":
		return nil
	default:
		return jsjson.Marshal("auto")
	}
	name := parsed.Get("name").String()
	if nativeComputer && name == "computer" {
		return jsjson.Object(jsjson.Field{Name: "type", Value: jsjson.Marshal("computer")})
	}
	if !emitted[name] {
		return nil
	}
	return jsjson.Object(
		jsjson.Field{Name: "type", Value: jsjson.Marshal("function")},
		jsjson.Field{Name: "name", Value: jsjson.Marshal(name)},
	)
}
