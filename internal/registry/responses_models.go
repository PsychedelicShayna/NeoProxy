package registry

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	awsauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/aws"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/neopicompat"
	"github.com/tidwall/gjson"
)

// Responses providers: the openai-responses hosts NeoPi serves through its
// generic Responses transport and a per-provider catalog.
const (
	// ResponsesMeta is NeoPi's `meta` provider: a pay-as-you-go Model API key.
	ResponsesMeta = "meta"
	// ResponsesMuseCode is NeoPi's `muse-code` provider: the Muse subscription,
	// signed in on a Meta account and served through a minted Model API key.
	ResponsesMuseCode   = "muse-code"
	ResponsesSakana     = "sakana"
	ResponsesAbliterate = "abliteration"
	// ResponsesBedrockMantle is NeoPi's `bedrock-mantle` provider: OpenAI models
	// on Amazon Bedrock's Responses endpoint, whose catalog base URL carries a
	// `{region}` placeholder the transport resolves per request.
	ResponsesBedrockMantle = "bedrock-mantle"
	// ResponsesOpenAI is NeoPi's first-party `openai` provider: an OpenAI
	// Platform API key on the official Responses endpoint.
	ResponsesOpenAI = "openai"
)

// responsesNeoPiJSON is NeoPi's resolved catalogs for the Responses lane,
// exported by runtime/executor/testdata/capture_responses_npi_profiles.ts
// --registry: each provider's seed rows (catalog KDL through buildModel) and
// the rows a roster id without a seed becomes, by category.
//
//go:embed models/responses_neopi.json
var responsesNeoPiJSON []byte

type responsesNeoPiExport struct {
	Seeds     map[string][]NeoPiModel          `json:"seeds"`
	Templates map[string]map[string]NeoPiModel `json:"templates"`
}

// responsesNeoPiTariffs reads each exported row's token tariff, which the
// unexported cost field cannot take from JSON itself.
type responsesNeoPiTariffs struct {
	Seeds     map[string][]struct{ Cost NeoPiCost }          `json:"seeds"`
	Templates map[string]map[string]struct{ Cost NeoPiCost } `json:"templates"`
}

var responsesNeoPiCatalogs = func() responsesNeoPiExport {
	var export responsesNeoPiExport
	var tariffs responsesNeoPiTariffs
	if err := json.Unmarshal(responsesNeoPiJSON, &export); err != nil {
		panic(fmt.Sprintf("registry: responses_neopi.json: %v", err))
	}
	if err := json.Unmarshal(responsesNeoPiJSON, &tariffs); err != nil {
		panic(fmt.Sprintf("registry: responses_neopi.json tariffs: %v", err))
	}
	for provider, rows := range export.Seeds {
		for i := range rows {
			rows[i].cost = tariffs.Seeds[provider][i].Cost
		}
	}
	for provider, templates := range export.Templates {
		for category, row := range templates {
			row.cost = tariffs.Templates[provider][category].Cost
			templates[category] = row
		}
	}
	return export
}()

// DiscoveredResponsesModel is one `/v1/models` entry as NeoPi's
// fetchOpenAICompatibleModels reads it.
type DiscoveredResponsesModel struct {
	ID                  string
	Name                string
	ContextLength       int
	MaxCompletionTokens int
}

// ResponsesProviderBaseURL is the endpoint NeoPi's catalog binds to a Responses provider.
func ResponsesProviderBaseURL(provider string) string {
	if seeds := responsesNeoPiCatalogs.Seeds[provider]; len(seeds) > 0 {
		return seeds[0].BaseURL
	}
	return ""
}

// responsesAuthoritative is dynamicModelsAuthoritative: a successful roster
// replaces the seed instead of extending it. Meta's PAYG manager keeps its
// seed rows (ids "the bundle has not been regenerated with" included), and
// OpenAI keeps its whole known catalog beside every id the API announces: a
// model pulled from discoverability, or never announced, still exists at the
// endpoint.
func responsesAuthoritative(provider string) bool {
	return provider != ResponsesMeta && provider != ResponsesOpenAI
}

// IsResponsesExcluded is NeoPi's exclude-models rule for Meta: image, voice
// and speech-model ids never reach the chat catalog.
func IsResponsesExcluded(provider, id string) bool {
	if provider != ResponsesMeta && provider != ResponsesMuseCode {
		return false
	}
	for _, prefix := range []string{"muse-image-", "muse-voice-", "sam-"} {
		if strings.HasPrefix(id, prefix) {
			return true
		}
	}
	return false
}

// ResponsesSeed returns NeoPi's bundled rows for provider, cloned.
func ResponsesSeed(provider string) []NeoPiModel {
	seeds := responsesNeoPiCatalogs.Seeds[provider]
	out := make([]NeoPiModel, len(seeds))
	for i := range seeds {
		out[i] = *seeds[i].Clone()
	}
	return out
}

var (
	museSparkLineage = regexp.MustCompile(`^(?:.*[-/])?muse-spark-(\d+)\.(\d+)(?:\.(\d+))?(-contributor)?$`)
	sakanaFuguID     = regexp.MustCompile(`(?i)^fugu(?:$|-)`)
	// bedrockMantleBaseURL is Bedrock Mantle's Responses address in any region,
	// or the catalog's own `{region}` template.
	bedrockMantleBaseURL = regexp.MustCompile(`(?i)^https://bedrock-mantle\.(?:[a-z0-9-]+|\{region\})\.api\.aws/openai/v1$`)
)

// museLineageRow is museSparkLineageSpec: a Muse Spark revision the seed lacks
// inherits the newest seeded revision of its billing tier, keeps the seed's
// limits and prices, drops the reviewed `max` ladder for the provider's
// five-tier one, and takes a name derived from its revision.
func museLineageRow(provider, id string) *NeoPiModel {
	match := museSparkLineage.FindStringSubmatch(id)
	if match == nil {
		return nil
	}
	major, _ := strconv.Atoi(match[1])
	minor, _ := strconv.Atoi(match[2])
	patch := 0
	if match[3] != "" {
		patch, _ = strconv.Atoi(match[3])
	}
	revision := fmt.Sprintf("%d.%d", major, minor)
	if patch != 0 {
		revision = fmt.Sprintf("%d.%d.%d", major, minor, patch)
	}
	contributor := match[4] != ""
	var template *NeoPiModel
	for i := range responsesNeoPiCatalogs.Seeds[provider] {
		seed := &responsesNeoPiCatalogs.Seeds[provider][i]
		seedMatch := museSparkLineage.FindStringSubmatch(seed.ID)
		if seedMatch == nil || (seedMatch[4] != "") != contributor {
			continue
		}
		if template == nil || museRevisionLess(museSparkLineage.FindStringSubmatch(template.ID), seedMatch) {
			template = seed
		}
	}
	if template == nil {
		return nil
	}
	row := template.Clone()
	row.ID = id
	row.Name = "Muse Spark " + revision
	if contributor {
		row.Name += " (C)"
	}
	row.Thinking = &NeoPiThinking{Efforts: []string{"minimal", "low", "medium", "high", "xhigh"}, Mode: "effort"}
	return row
}

func museRevisionLess(a, b []string) bool {
	for i := 1; i <= 3; i++ {
		x, _ := strconv.Atoi(a[i])
		y, _ := strconv.Atoi(b[i])
		if x != y {
			return x < y
		}
	}
	return false
}

// responsesDiscoveredRow maps one roster entry as the provider's NeoPi
// mapModel does: the seed row (or, for Meta, its lineage row) supplies the
// capability facts; the roster supplies the name and positive limits.
func responsesDiscoveredRow(provider string, entry DiscoveredResponsesModel) *NeoPiModel {
	var reference *NeoPiModel
	for i := range responsesNeoPiCatalogs.Seeds[provider] {
		if seed := &responsesNeoPiCatalogs.Seeds[provider][i]; seed.ID == entry.ID {
			reference = seed
			break
		}
	}
	if reference == nil && (provider == ResponsesMeta || provider == ResponsesMuseCode) {
		reference = museLineageRow(provider, entry.ID)
	}
	if reference != nil {
		row := reference.Clone()
		row.ID = entry.ID
		if entry.Name != "" {
			row.Name = entry.Name
		}
		if entry.ContextLength > 0 {
			row.ContextWindow = entry.ContextLength
		}
		if entry.MaxCompletionTokens > 0 {
			row.MaxTokens = entry.MaxCompletionTokens
		}
		row.provenance = responsesListingProvenance(entry)
		return row
	}
	return responsesUnseededRow(provider, entry)
}

// responsesListingProvenance is what a Responses roster entry states itself:
// its positive limits. Everything else (the reference's or template's
// limits, and every price) is the bundled catalog's.
func responsesListingProvenance(entry DiscoveredResponsesModel) *listingProvenance {
	from := bundledProvenance
	from.contextWindow, from.maxTokens = entry.ContextLength <= 0, entry.MaxCompletionTokens <= 0
	return &from
}

// responsesUnseededRow is a roster id with no reference: fetchOpenAICompatibleModels'
// defaults (text input, unknown limits) resolved by the provider's category
// rules. nil means the row could not be built and is not offered.
func responsesUnseededRow(provider string, entry DiscoveredResponsesModel) *NeoPiModel {
	name := entry.ID
	if entry.Name != "" {
		name = entry.Name
	}
	if provider == ResponsesBedrockMantle || provider == ResponsesOpenAI {
		// mapWithBundledReference without a reference keeps the defaults, so
		// buildModel's compat engine decides the row from its id alone.
		row, err := neoPiBuildRow(provider, ResponsesProviderBaseURL(provider),
			&neoPiSpec{id: entry.ID, name: name, api: neopicompat.APIOpenAIResponses, input: []string{"text"}})
		if err != nil {
			return nil
		}
		// An id OpenAI announces before any catalog knows it keeps the limits
		// the listing reports, so usage and context accounting use them.
		if provider == ResponsesOpenAI {
			if entry.ContextLength > 0 {
				row.ContextWindow = entry.ContextLength
			}
			if entry.MaxCompletionTokens > 0 {
				row.MaxTokens = entry.MaxCompletionTokens
			}
		}
		row.provenance = responsesListingProvenance(entry)
		return row
	}
	templates := responsesNeoPiCatalogs.Templates[provider]
	var template NeoPiModel
	switch provider {
	case ResponsesMeta, ResponsesMuseCode:
		// Muse Spark and Wonder are bounded lineages: an unrecognized revision
		// is not offered an unverified ladder.
		if strings.Contains(entry.ID, "muse-spark") || strings.Contains(entry.ID, "muse-wonder") {
			template = templates["bounded"]
		} else {
			template = templates["unknown"]
		}
	case ResponsesSakana:
		if sakanaFuguID.MatchString(entry.ID) {
			template = templates["fugu"]
		} else {
			template = templates["plain"]
		}
	default:
		template = templates["unseeded"]
	}
	row := template.Clone()
	row.ID = entry.ID
	row.Name = name
	row.provenance = responsesListingProvenance(entry)
	return row
}

// ResponsesNeoPiModels is NeoPi's model-manager result for provider over a
// discovered roster: seeds first in declaration order (only those the roster
// lists when the provider is authoritative), then roster-only ids sorted as
// fetchOpenAICompatibleModels sorts them. A nil roster (discovery has not
// answered) is the seed.
func ResponsesNeoPiModels(provider string, listed []DiscoveredResponsesModel) []NeoPiModel {
	seeds := ResponsesSeed(provider)
	if listed == nil {
		return seeds
	}
	byID := map[string]DiscoveredResponsesModel{}
	for _, entry := range listed {
		if entry.ID == "" || IsResponsesExcluded(provider, entry.ID) {
			continue
		}
		byID[entry.ID] = entry
	}
	ids := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return localeLess(ids[i], ids[j]) })
	var out []NeoPiModel
	seeded := map[string]bool{}
	for _, seed := range seeds {
		seeded[seed.ID] = true
		entry, listedID := byID[seed.ID]
		switch {
		case listedID:
			if row := responsesDiscoveredRow(provider, entry); row != nil {
				out = append(out, *row)
			}
		case !responsesAuthoritative(provider):
			out = append(out, seed)
		}
	}
	for _, id := range ids {
		if !seeded[id] {
			if row := responsesDiscoveredRow(provider, byID[id]); row != nil {
				out = append(out, *row)
			}
		}
	}
	return out
}

// localeLess approximates String.prototype.localeCompare for the ASCII ids
// providers list: case-insensitive first, lowercase before uppercase on ties.
func localeLess(a, b string) bool {
	la, lb := strings.ToLower(a), strings.ToLower(b)
	if la != lb {
		return la < lb
	}
	return a > b
}

// ResponsesNeoPiModel resolves a configured id: the roster-derived row for a
// listed id, the seed for a seeded one, else the unseeded default so a
// configured model stays servable.
func ResponsesNeoPiModel(provider, id string, listed []DiscoveredResponsesModel) *NeoPiModel {
	for _, row := range ResponsesNeoPiModels(provider, listed) {
		if row.ID == id {
			return row.Clone()
		}
	}
	if IsResponsesExcluded(provider, id) {
		return nil
	}
	return responsesDiscoveredRow(provider, DiscoveredResponsesModel{ID: id})
}

// ResponsesModels is ResponsesNeoPiModels as registry models owned by ownedBy.
func ResponsesModels(provider, ownedBy, modelType string, listed []DiscoveredResponsesModel) []*ModelInfo {
	rows := ResponsesNeoPiModels(provider, listed)
	out := make([]*ModelInfo, 0, len(rows))
	for i := range rows {
		model := rows[i].Clone()
		info := &ModelInfo{ID: model.ID, MetadataModelID: model.ID, Object: "model", OwnedBy: ownedBy, Type: modelType, Name: model.ID,
			DisplayName: model.Name, ContextLength: model.ContextWindow, MaxContextLength: model.ContextWindow, MaxCompletionTokens: model.MaxTokens,
			SupportedInputModalities: slices.Clone(model.Input), NeoPi: model}
		if model.Reasoning && model.Thinking != nil {
			info.Thinking = &ThinkingSupport{Levels: slices.Clone(model.Thinking.Efforts), ZeroAllowed: true}
		}
		out = append(out, info)
	}
	return out
}

// ResponsesProviderForBaseURL names the Responses provider whose catalog
// address is baseURL (Sakana, Abliteration; Meta's Model API; Bedrock Mantle in
// any region), or "" when none is. Trailing slashes and case do not matter.
func ResponsesProviderForBaseURL(baseURL string) string {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		return ""
	}
	for _, provider := range []string{ResponsesSakana, ResponsesAbliterate, ResponsesMeta} {
		if strings.EqualFold(baseURL, strings.TrimRight(ResponsesProviderBaseURL(provider), "/")) {
			return provider
		}
	}
	if bedrockMantleBaseURL.MatchString(baseURL) {
		return ResponsesBedrockMantle
	}
	return ""
}

// BedrockMantleBaseURL is prepareBedrockMantleRequest's endpoint: the
// address's `{region}` becomes the region NeoPi's resolveAwsRegion selects from
// the environment (AWS_REGION, AWS_DEFAULT_REGION, the shared-config profile,
// else us-east-1). An address that names its region is kept.
func BedrockMantleBaseURL(baseURL string) string {
	if !strings.Contains(baseURL, "{region}") {
		return baseURL
	}
	return strings.ReplaceAll(baseURL, "{region}", awsauth.EncodeURIComponent(awsauth.ResolveRegion("", "")))
}

// ParseResponsesRoster reads a `/models` body as NeoPi's
// extractModelEntries does: a bare array, or an envelope whose data, models,
// result or items member (first that parses) holds the array. Entries without
// a string id are skipped. nil means the body is not a model list.
func ParseResponsesRoster(body []byte) []DiscoveredResponsesModel {
	return rosterFromNode(gjson.ParseBytes(body))
}

func rosterFromNode(node gjson.Result) []DiscoveredResponsesModel {
	if node.IsArray() {
		out := []DiscoveredResponsesModel{}
		for _, entry := range node.Array() {
			id := entry.Get("id")
			if id.Type != gjson.String || id.String() == "" {
				continue
			}
			model := DiscoveredResponsesModel{ID: id.String()}
			if name := entry.Get("name"); name.Type == gjson.String {
				model.Name = name.String()
			}
			if value := entry.Get("context_length"); value.Type == gjson.Number && value.Float() > 0 {
				model.ContextLength = int(value.Float())
			}
			if value := entry.Get("max_completion_tokens"); value.Type == gjson.Number && value.Float() > 0 {
				model.MaxCompletionTokens = int(value.Float())
			}
			out = append(out, model)
		}
		return out
	}
	if !node.IsObject() {
		return nil
	}
	for _, key := range []string{"data", "models", "result", "items"} {
		if candidate := node.Get(key); candidate.Exists() {
			if nested := rosterFromNode(candidate); nested != nil {
				return nested
			}
		}
	}
	return nil
}
