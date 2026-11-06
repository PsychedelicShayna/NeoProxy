// Package neopieffort ports NeoPi's reasoning-effort fallback
// (pi-ai providers/openai-reasoning-fallback.ts): when an OpenAI-family
// server rejects the requested reasoning effort and names the values it
// accepts, the request is retried with the nearest accepted one.
package neopieffort

import (
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Kind is what a fallback does to the request.
type Kind int

const (
	// Remap sets the effort to Fallback.Value in every spelling it has.
	Remap Kind = iota
	// Drop removes the effort (NeoPi's null fallback).
	Drop
	// StripTemplateKwarg removes chat_template_kwargs.reasoning_effort and
	// keeps its value on the top-level reasoning_effort field.
	StripTemplateKwarg
)

// Fallback is OpenAIReasoningEffortFallback.
type Fallback struct {
	Kind  Kind
	Value string
}

// Marker identifies a fallback for the once-per-request retry guard.
func (f Fallback) Marker() string {
	switch f.Kind {
	case Drop:
		return "null"
	case StripTemplateKwarg:
		return "Symbol(strip-template-kwarg-reasoning-effort)"
	}
	return f.Value
}

var enabledValues = []string{"minimal", "low", "medium", "high", "xhigh", "max"}

var valueRank = map[string]int{"minimal": 0, "low": 1, "medium": 2, "high": 3, "xhigh": 4, "max": 5}

var knownValue = map[string]bool{"none": true, "minimal": true, "low": true, "medium": true, "high": true, "xhigh": true, "max": true}

var (
	reasoningEffortFieldPattern = regexp.MustCompile(`(?i)reasoning[_. ]?effort|reasoning value|(?:valid|supported|allowed) (?:levels?|values?)`)
	effortFieldPattern          = regexp.MustCompile(`(?i)reasoning[_. ]?effort|reasoning value`)
	allowedLevelsPattern        = regexp.MustCompile(`(?i)(?:valid|supported|allowed) levels?`)
	reasoningContentPattern     = regexp.MustCompile(`(?i)reasoning[_ ]content`)
	verdictPatterns             = []*regexp.Regexp{
		regexp.MustCompile(`(?i)invalid[^\n]*(?:reasoning[_. ]?effort|reasoning value)`),
		regexp.MustCompile(`(?i)(?:reasoning[_. ]?effort|reasoning value)[^\n]*(?:invalid|unsupported|not supported|not permitted|must be|expected|unknown|unexpected|unrecognized)`),
		regexp.MustCompile(`(?i)(?:unsupported|not supported|not permitted|unknown|unexpected|unrecognized|extra)[^\n]*(?:reasoning[_. ]?effort|reasoning value)`),
	}
	quotedValuePattern    = regexp.MustCompile("(?i)[\"'`](none|minimal|low|medium|high|xhigh|max)[\"'`]")
	allowedListPattern    = regexp.MustCompile(`(?i)(?:must be|one of|allowed values?|supported values?(?: are)?|expected|(?:valid|supported|allowed) levels?(?: are)?)[^.\n]+`)
	bareValuePattern      = regexp.MustCompile(`(?i)\b(none|minimal|low|medium|high|xhigh|max)\b`)
	allowedCuePattern     = regexp.MustCompile(`(?i)must be|one of|allowed values?|supported values?|expected|(?:valid|supported|allowed) levels?`)
	templateKwargPattern  = regexp.MustCompile(`(?i)chat_template_kwargs[^\n]{0,120}reasoning[_. ]?effort|reasoning[_. ]?effort[^\n]{0,120}chat_template_kwargs`)
	fieldRejectionPattern = regexp.MustCompile(`(?i)invalid|unsupported|not supported|not permitted|unknown|unexpected|unrecognized|rejected|extra input`)
)

// rejection is the error a server answered with: its status, decoded body,
// raw body text and the message NeoPi's thrown OpenAIHttpError carries.
type rejection struct {
	status int
	body   gjson.Result
	text   string
	thrown string
}

// maxDetailChars is openai-http's MAX_DETAIL_CHARS, in UTF-16 code units.
const maxDetailChars = 4096

// newRejection is captureOpenAIHttpError: a blank body is no body, a body
// that is not JSON has no fields, and the thrown message is the status and
// parseEnvelope's detail.
func newRejection(status int, errorBody []byte) rejection {
	r := rejection{status: status, text: string(errorBody)}
	if strings.TrimSpace(r.text) == "" {
		r.text = ""
	} else if gjson.Valid(r.text) {
		r.body = gjson.Parse(r.text)
	}
	detail := envelopeDetail(r.body, r.text)
	if detail == "" {
		r.thrown = fmt.Sprintf("%d status code (no body)", status)
		return r
	}
	r.thrown = fmt.Sprintf("%d %s", status, truncateUTF16(detail, maxDetailChars))
	return r
}

// envelopeDetail is OpenAIHttpError.parseEnvelope's detail: error.message
// of an error object, a string-valued error, the body's own message, else
// the raw body.
func envelopeDetail(body gjson.Result, text string) string {
	if !body.IsObject() {
		return text
	}
	nonEmpty := func(value gjson.Result) bool { return value.Type == gjson.String && value.String() != "" }
	envelope := body.Get("error")
	switch {
	case envelope.Type == gjson.JSON:
		if message := envelope.Get("message"); nonEmpty(message) {
			return message.String()
		}
		return text
	case nonEmpty(envelope):
		return envelope.String()
	case nonEmpty(body.Get("message")):
		return body.Get("message").String()
	}
	return text
}

// truncateUTF16 is String.prototype.slice(0, limit), keeping whole runes.
func truncateUTF16(text string, limit int) string {
	units := 0
	for index, r := range text {
		width := 1
		if r > 0xFFFF {
			width = 2
		}
		if units+width > limit {
			return text[:index]
		}
		units += width
	}
	return text
}

// field is capturedStringField: error.<name>, else the body's own <name>.
func (r rejection) field(name string) string {
	if value := r.body.Get("error." + name); value.Type == gjson.String {
		return value.String()
	}
	if value := r.body.Get(name); value.Type == gjson.String {
		return value.String()
	}
	return ""
}

// message is collectMessageParts: the thrown error's message, the body's
// message, param, code and type, and the raw body, newline-joined.
func (r rejection) message() string {
	var parts []string
	for _, part := range []string{r.thrown, r.field("message"), r.field("param"), r.field("code"), r.field("type"), r.text} {
		if strings.TrimSpace(part) != "" {
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, "\n")
}

func (r rejection) badRequest() bool {
	return r.status == http.StatusBadRequest || r.status == http.StatusUnprocessableEntity
}

// Resolve is resolveOpenAIReasoningEffortFallback for a rejected request
// body. ok is false when the rejection is not about the reasoning effort.
func Resolve(status int, errorBody, params []byte, explicitDisable bool) (Fallback, bool) {
	r := newRejection(status, errorBody)
	request := gjson.ParseBytes(params)
	if strip, ok := resolveStripTemplateKwarg(r, request); ok {
		return strip, true
	}
	current := readEffort(request)
	if current == "" || !knownValue[strings.ToLower(current)] {
		return Fallback{}, false
	}
	if !isInvalidEffortError(r, current) {
		return Fallback{}, false
	}
	allowed, cued := parseAllowedValues(r.message(), current)
	normalized := strings.ToLower(current)
	if !cued {
		return Fallback{Kind: Drop}, true
	}
	if explicitDisable {
		if normalized != "none" && allowed["none"] {
			return Fallback{Value: "none"}, true
		}
		if lowest := lowestEnabled(allowed); lowest != "" && lowest != normalized {
			return Fallback{Value: lowest}, true
		}
		return Fallback{Kind: Drop}, true
	}
	if normalized == "none" {
		return Fallback{Kind: Drop}, true
	}
	if nearest := nearestEnabled(normalized, allowed); nearest != "" {
		return Fallback{Value: nearest}, true
	}
	return Fallback{Kind: Drop}, true
}

// readEffort is readOpenAIReasoningEffort.
func readEffort(params gjson.Result) string {
	for _, path := range []string{"reasoning_effort", "reasoning.effort", "chat_template_kwargs.reasoning_effort"} {
		if value := params.Get(path); value.Type == gjson.String {
			return value.String()
		}
	}
	return ""
}

func mentionsEffort(r rejection) bool {
	return reasoningEffortFieldPattern.MatchString(r.field("param")) || reasoningEffortFieldPattern.MatchString(r.field("code")) ||
		reasoningEffortFieldPattern.MatchString(r.field("type")) || reasoningEffortFieldPattern.MatchString(r.message())
}

func isInvalidEffortError(r rejection, current string) bool {
	if !r.badRequest() || !mentionsEffort(r) {
		return false
	}
	message := r.message()
	if reasoningContentPattern.MatchString(message) && !reasoningEffortFieldPattern.MatchString(message) {
		return false
	}
	namesField := effortFieldPattern.MatchString(message)
	param := r.field("param")
	other := !namesField && !effortFieldPattern.MatchString(param) && strings.TrimSpace(param) != ""
	if other {
		return false
	}
	for _, pattern := range verdictPatterns {
		if pattern.MatchString(message) {
			return true
		}
	}
	if strings.ToLower(current) != "none" && !namesField && !allowedLevelsPattern.MatchString(message) {
		return false
	}
	quoted := "[\"'`]" + regexp.QuoteMeta(current) + "[\"'`]"
	return regexp.MustCompile(`(?i)(?:invalid|unsupported|not supported)[^\n]*`+quoted).MatchString(message) ||
		regexp.MustCompile(`(?i)`+quoted+`[^\n]*(?:invalid|unsupported|not supported)`).MatchString(message)
}

func parseKnownValues(text string) map[string]bool {
	values := map[string]bool{}
	for _, match := range quotedValuePattern.FindAllStringSubmatch(text, -1) {
		values[strings.ToLower(match[1])] = true
	}
	if list := allowedListPattern.FindString(text); list != "" {
		for _, match := range bareValuePattern.FindAllStringSubmatch(list, -1) {
			values[strings.ToLower(match[1])] = true
		}
	}
	return values
}

// parseAllowedValues is parseAllowedReasoningValues; cued is false where
// NeoPi returns undefined (no allowed-values cue and no other value named).
func parseAllowedValues(message, current string) (map[string]bool, bool) {
	values := parseKnownValues(message)
	delete(values, strings.ToLower(current))
	if !allowedCuePattern.MatchString(message) && len(values) == 0 {
		return nil, false
	}
	return values, true
}

func lowestEnabled(allowed map[string]bool) string {
	for _, value := range enabledValues {
		if allowed[value] {
			return value
		}
	}
	return ""
}

func nearestEnabled(current string, allowed map[string]bool) string {
	var ordered []string
	for _, value := range enabledValues {
		if allowed[value] {
			ordered = append(ordered, value)
		}
	}
	if len(ordered) == 0 {
		return ""
	}
	switch {
	case current == "minimal" && allowed["low"]:
		return "low"
	case current == "xhigh" && allowed["max"]:
		return "max"
	case current == "xhigh" && allowed["high"]:
		return "high"
	case current == "max" && allowed["xhigh"]:
		return "xhigh"
	}
	currentRank, ok := valueRank[current]
	if !ok {
		return ""
	}
	best, bestDistance, bestRank := "", math.MaxInt, math.MinInt
	for _, candidate := range ordered {
		if candidate == current {
			continue
		}
		rank := valueRank[candidate]
		distance := rank - currentRank
		if distance < 0 {
			distance = -distance
		}
		if distance < bestDistance || distance == bestDistance && rank > bestRank {
			best, bestDistance, bestRank = candidate, distance, rank
		}
	}
	return best
}

func resolveStripTemplateKwarg(r rejection, params gjson.Result) (Fallback, bool) {
	effort := params.Get("chat_template_kwargs.reasoning_effort")
	if effort.Type != gjson.String || !r.badRequest() {
		return Fallback{}, false
	}
	message := r.message()
	if !templateKwargPattern.MatchString(message) || !fieldRejectionPattern.MatchString(message) {
		return Fallback{}, false
	}
	if _, cued := parseAllowedValues(message, effort.String()); cued {
		return Fallback{}, false
	}
	return Fallback{Kind: StripTemplateKwarg}, true
}

// Apply is applyOpenAIReasoningEffortFallback over a JSON request body;
// changed is false when the body had no effort to change.
func Apply(params []byte, fallback Fallback) (out []byte, changed bool) {
	out = params
	root := gjson.ParseBytes(params)
	if fallback.Kind == StripTemplateKwarg {
		effort := root.Get("chat_template_kwargs.reasoning_effort")
		if effort.Type != gjson.String {
			return params, false
		}
		out = deleteTemplateKwarg(out)
		if gjson.GetBytes(out, "reasoning_effort").Type != gjson.String {
			out, _ = sjson.SetBytes(out, "reasoning_effort", effort.String())
		}
		return out, true
	}
	if root.Get("reasoning_effort").Type == gjson.String {
		if fallback.Kind == Drop {
			out, _ = sjson.DeleteBytes(out, "reasoning_effort")
		} else {
			out, _ = sjson.SetBytes(out, "reasoning_effort", fallback.Value)
		}
		changed = true
	}
	if reasoning := gjson.GetBytes(out, "reasoning"); reasoning.IsObject() && reasoning.Get("effort").Type == gjson.String {
		if fallback.Kind == Drop {
			out, _ = sjson.DeleteBytes(out, "reasoning.effort")
			if len(gjson.GetBytes(out, "reasoning").Map()) == 0 {
				out, _ = sjson.DeleteBytes(out, "reasoning")
			}
		} else {
			out, _ = sjson.SetBytes(out, "reasoning.effort", fallback.Value)
		}
		changed = true
	}
	if gjson.GetBytes(out, "chat_template_kwargs.reasoning_effort").Type == gjson.String {
		if fallback.Kind == Drop {
			out = deleteTemplateKwarg(out)
		} else {
			out, _ = sjson.SetBytes(out, "chat_template_kwargs.reasoning_effort", fallback.Value)
		}
		changed = true
	}
	return out, changed
}

// deleteTemplateKwarg removes chat_template_kwargs.reasoning_effort and the
// kwargs object when that leaves it empty.
func deleteTemplateKwarg(params []byte) []byte {
	out, _ := sjson.DeleteBytes(params, "chat_template_kwargs.reasoning_effort")
	if len(gjson.GetBytes(out, "chat_template_kwargs").Map()) == 0 {
		out, _ = sjson.DeleteBytes(out, "chat_template_kwargs")
	}
	return out
}
