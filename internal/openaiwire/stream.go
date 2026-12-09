package openaiwire

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/neopieffort"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/neopiretry"
	"github.com/tidwall/gjson"
)

const (
	// maxAttempts is postOpenAIStream's DEFAULT_MAX_ATTEMPTS.
	maxAttempts = 6
	// maxTransientStreamRetries and transientStreamRetryDelay are
	// OPENAI_RESPONSES_MAX_TRANSIENT_STREAM_RETRIES and its delay.
	maxTransientStreamRetries = 1
	transientStreamRetryDelay = 500 * time.Millisecond
)

var (
	concurrencyAdmissionBody = regexp.MustCompile(`"rate_limit_type"\s*:\s*"max_parallel_requests"`)
	bodyReadTimeoutPattern   = regexp.MustCompile(`(?i)\btimed out reading request body\b`)
)

// HTTPError is OpenAIHttpError: a non-2xx terminal response.
type HTTPError struct {
	Status int
	Header http.Header
	Body   []byte
}

func (e *HTTPError) Error() string {
	detail := gjson.GetBytes(e.Body, "error.message").String()
	if detail == "" {
		detail = strings.TrimSpace(string(e.Body))
	}
	if detail == "" {
		return fmt.Sprintf("%d status code (no body)", e.Status)
	}
	return fmt.Sprintf("%d %s", e.Status, detail)
}

// StreamError is a failure the stream itself reported or a stream that ended
// before a terminal response event.
type StreamError struct {
	Message string
	// Event is the failure frame, when the server sent one.
	Event      []byte
	incomplete bool
	retryable  bool
}

func (e *StreamError) Error() string { return e.Message }

// IsIncompleteStream reports a stream that ended before a terminal event.
func IsIncompleteStream(err error) bool {
	var streamErr *StreamError
	return errors.As(err, &streamErr) && streamErr.incomplete
}

// FailureEvent returns the upstream terminal failure frame, including through
// wrapped errors. Text-only failures and incomplete streams have no frame.
func FailureEvent(err error) []byte {
	var inBand *InBandError
	if errors.As(err, &inBand) {
		return inBand.Event
	}
	var streamErr *StreamError
	if errors.As(err, &streamErr) {
		return streamErr.Event
	}
	return nil
}

// Turn sends one shaped request with NeoPi's transport policy.
type Turn struct {
	Request *Request
	// Finalize applies the proxy's payload rules to the final body once.
	Finalize func([]byte) []byte
	// Do sends one HTTP attempt.
	Do   func(*http.Request) (*http.Response, error)
	Wait func(ctx context.Context, delay time.Duration) error
	// Chain, when set, sends the turn as NeoPi's stateful previous_response_id
	// chain. Request.Body then holds the full params and Finalize runs on
	// whichever body each attempt sends.
	Chain *Chain
	// SupportsImageDetailOriginal is the model's compat for replay sanitization.
	SupportsImageDetailOriginal bool
	// EffortFallback retries a rejected reasoning effort with the nearest
	// value the server accepts, once per value (Azure's buildParams loop).
	EffortFallback bool
}

// replayUnsafe is isOpenAIResponsesReplayUnsafeEvent: once such an event
// reaches the client, a failed stream can no longer be retried silently.
func replayUnsafe(event gjson.Result) bool {
	switch event.Get("type").String() {
	case "response.output_text.delta", "response.refusal.delta", "response.reasoning_summary_text.delta",
		"response.reasoning_text.delta", "response.function_call_arguments.delta", "response.custom_tool_call_input.delta":
		delta := event.Get("delta")
		return delta.Type == gjson.String && delta.String() != ""
	case "response.reasoning_summary_part.done", "response.output_item.done":
		return true
	}
	return false
}

func terminalEvent(kind string) bool {
	switch kind {
	case "response.completed", "response.incomplete", "response.done":
		return true
	}
	return false
}

// responseFailure keeps the source terminal-error envelope distinct from the
// in-band throttle probe. In particular, server_error has no implied HTTP
// status: its original code/message supplies the transient retry flag.
func responseFailure(event gjson.Result, frame []byte) error {
	kind := event.Get("type").String()
	response := event.Get("response")
	status := response.Get("status").String()
	if kind != "response.failed" && (!terminalEvent(kind) || status != "failed" && status != "cancelled") {
		if terminalEvent(kind) && status == "incomplete" && response.Get("incomplete_details.reason").String() == "content_filter" {
			return &StreamError{Message: "incomplete: content_filter", Event: frame}
		}
		return nil
	}
	details := response.Get("incomplete_details")
	if !details.Exists() || details.Type == gjson.Null {
		if inBand := classifyInBandFrame(frame); inBand != nil {
			return inBand
		}
	}
	failure := response.Get("error")
	if !failure.Exists() || failure.Type == gjson.Null {
		failure = response.Get("status_details.error")
	}
	message := "Unknown error (no error details in response)"
	if failure.Exists() && failure.Type != gjson.Null {
		code, detail := failure.Get("code").String(), failure.Get("message").String()
		if code == "" {
			code = "unknown"
		}
		if detail == "" {
			detail = "no message"
		}
		message = code + ": " + detail
	} else if reason := details.Get("reason").String(); reason != "" {
		message = "incomplete: " + reason
	} else if reason := response.Get("status_details.reason"); kind != "response.failed" && reason.Type == gjson.String && reason.String() != "" {
		message = "status_details: " + reason.String()
	}
	return &StreamError{Message: message, Event: frame, retryable: !providerMalformedOutput.MatchString(message) && providerRetryableMessage(message)}
}

// Run streams the turn's events to emit. Events before the first
// replay-unsafe event are held so one transient stream failure can be retried
// without the client seeing a duplicate, as NeoPi buffers its attempt stream.
func (t *Turn) Run(ctx context.Context, emit func([]byte) error) error {
	if t.Wait == nil {
		t.Wait = neopiretry.Sleep
	}
	params := t.Request.Body
	body := params
	var previousID string
	var epoch uint64
	var output *chainOutput
	if t.Chain != nil {
		params, body, previousID, epoch = t.Chain.open(params)
		output = &chainOutput{}
	}
	finalize := func(b []byte) []byte {
		if t.Finalize != nil {
			return t.Finalize(b)
		}
		return b
	}
	body = finalize(body)
	triedFallbacks := map[string]bool{}
	for attempt := 0; ; attempt++ {
		if output != nil {
			output.reset()
		}
		live, err := t.attempt(ctx, body, emit, output)
		if err == nil {
			if t.Chain != nil {
				t.Chain.complete(params, output, previousID != "", t.SupportsImageDetailOriginal, epoch)
			}
			return nil
		}
		if previousID != "" && !live && ctx.Err() == nil {
			// The server rejected the chain baseline: retry once with the full
			// transcript. Structurally cannot loop, the retry carries no
			// previous_response_id.
			if replay, ok := t.Chain.rejected(err, params, epoch); ok {
				previousID = ""
				params = replay
				body = finalize(params)
				attempt--
				continue
			}
		}
		var httpErr *HTTPError
		if t.EffortFallback && t.Chain == nil && !live && ctx.Err() == nil && errors.As(err, &httpErr) {
			// The fallback rewrites the shaped params; the payload rules then
			// run again on the rewritten body, so they keep the last word.
			if fallback, ok := neopieffort.Resolve(httpErr.Status, httpErr.Body, params, false); ok && !triedFallbacks[fallback.Marker()] {
				triedFallbacks[fallback.Marker()] = true
				if rewritten, changed := neopieffort.Apply(params, fallback); changed {
					params = rewritten
					body = finalize(params)
					attempt--
					continue
				}
			}
		}
		var streamErr *StreamError
		var inBand *InBandError
		retryable := err != nil && !live && attempt < maxTransientStreamRetries && ctx.Err() == nil &&
			(errors.As(err, &streamErr) && (streamErr.incomplete || streamErr.retryable) ||
				errors.As(err, &inBand) && inBand.retryable || isTransportFailure(err))
		if !retryable {
			if t.Chain != nil {
				t.Chain.fail(epoch)
			}
			return err
		}
		if errWait := t.Wait(ctx, transientStreamRetryDelay); errWait != nil {
			if t.Chain != nil {
				t.Chain.fail(epoch)
			}
			return errWait
		}
	}
}

func isTransportFailure(err error) bool {
	var httpErr *HTTPError
	var streamErr *StreamError
	var inBand *InBandError
	return !errors.As(err, &httpErr) && !errors.As(err, &streamErr) && !errors.As(err, &inBand) && !errors.Is(err, context.Canceled)
}

// attempt opens the stream and relays it; live reports whether any event was
// handed to emit.
func (t *Turn) attempt(ctx context.Context, body []byte, emit func([]byte) error, output *chainOutput) (live bool, err error) {
	// Keep the caller's cancellation, but impose no local response timeout:
	// a connection may be established long before response headers arrive.
	attemptCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	response, err := neopiretry.Do(attemptCtx, func(int) (*http.Response, error) {
		request, errRequest := http.NewRequestWithContext(attemptCtx, http.MethodPost, t.Request.URL, bytes.NewReader(body))
		if errRequest != nil {
			return nil, errRequest
		}
		request.Header = t.Request.Header.Clone()
		request.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
		request.Header.Set("Connection", "keep-alive")
		return t.Do(request)
	}, neopiretry.Options{
		MaxAttempts: maxAttempts,
		Wait:        t.Wait,
		ShouldRetry: func(response *http.Response, text string) bool {
			if strings.TrimSpace(response.Header.Get("rate_limit_type")) == "max_parallel_requests" || concurrencyAdmissionBody.MatchString(text) {
				return false
			}
			return !(response.StatusCode == http.StatusRequestTimeout && bodyReadTimeoutPattern.MatchString(text))
		},
	})
	if err != nil {
		return false, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		data, _ := io.ReadAll(response.Body)
		return false, &HTTPError{Status: response.StatusCode, Header: response.Header, Body: data}
	}
	var held [][]byte
	flush := func() error {
		for _, event := range held {
			if errEmit := emit(event); errEmit != nil {
				return errEmit
			}
		}
		held = nil
		return nil
	}
	sawTerminal := false
	reader := bufio.NewReaderSize(response.Body, 64<<10)
	var data bytes.Buffer
	dispatch := func() error {
		if data.Len() == 0 {
			return nil
		}
		frame := bytes.Clone(data.Bytes())
		data.Reset()
		if string(frame) == "[DONE]" {
			// NeoPi stops reading here; the sentinel is relayed so a client
			// that expects it after the terminal event still receives it.
			if errFlush := flush(); errFlush != nil {
				return errFlush
			}
			live = true
			if errEmit := emit(frame); errEmit != nil {
				return errEmit
			}
			return io.EOF
		}
		if !json.Valid(frame) {
			if inBand := classifyInBandText(string(frame)); inBand != nil {
				return inBand
			}
			return &StreamError{Message: "provider sent a non-JSON stream frame: " + string(frame)}
		}
		if text := gjson.ParseBytes(frame); text.Type == gjson.String {
			// A double-encoded proxy page: a throttle fails, anything else is no event.
			if inBand := classifyInBandText(text.String()); inBand != nil {
				return inBand
			}
			return nil
		}
		event := gjson.ParseBytes(frame)
		kind := event.Get("type").String()
		if failure := responseFailure(event, frame); failure != nil {
			return failure
		}
		if !terminalEvent(kind) {
			if inBand := classifyInBandFrame(frame); inBand != nil {
				return inBand
			}
			if kind == "error" || event.Get("error").Exists() ||
				event.Get("code").Exists() || event.Get("message").Exists() ||
				readInBandStatus(event.Get("status")) != 0 || inBandNonRetryableCode.MatchString(normalizeInBandCode(event.Get("type"))) {
				if kind == "error" {
					failure := event.Get("error")
					if !failure.Exists() || failure.Type == gjson.Null {
						failure = event
					}
					code, detail := "unknown", "no message"
					if value := failure.Get("code"); value.Exists() && value.Type != gjson.Null {
						code = value.String()
					}
					if value := failure.Get("message"); value.Exists() && value.Type != gjson.Null {
						detail = value.String()
					}
					message := "Error Code " + code + ": " + detail
					return &StreamError{Message: message, Event: frame, retryable: !providerMalformedOutput.MatchString(message) && providerRetryableMessage(message)}
				}
				message := event.Get("error.message").String()
				if message == "" {
					message = event.Get("message").String()
				}
				if message == "" {
					message = event.Get("response.error.message").String()
				}
				if message == "" {
					message = "An unknown error occurred"
				}
				return &StreamError{Message: message, Event: frame, retryable: providerRetryableMessage(message)}
			}
		}
		if output != nil {
			output.observe(event)
		}
		if terminalEvent(kind) {
			sawTerminal = true
		}
		if !live && (replayUnsafe(event) || sawTerminal) {
			live = true
		}
		held = append(held, frame)
		if live {
			if errFlush := flush(); errFlush != nil {
				return errFlush
			}
			if sawTerminal {
				return io.EOF
			}
		}
		return nil
	}
	for {
		line, errRead := reader.ReadBytes('\n')
		trimmed := bytes.TrimRight(line, "\r\n")
		switch {
		case len(trimmed) == 0 && len(line) > 0:
			if errDispatch := dispatch(); errDispatch != nil {
				if errDispatch == io.EOF {
					errRead = io.EOF
					break
				}
				return live, errDispatch
			}
		case bytes.HasPrefix(trimmed, []byte("data:")):
			value := bytes.TrimPrefix(trimmed[len("data:"):], []byte(" "))
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.Write(value)
		}
		if errRead != nil {
			if errRead == io.EOF {
				if errDispatch := dispatch(); errDispatch != nil && errDispatch != io.EOF {
					return live, errDispatch
				}
				if !sawTerminal {
					return live, &StreamError{Message: "OpenAI responses stream closed before a terminal response event was received", incomplete: true}
				}
				return live, flush()
			}
			if ctx.Err() != nil {
				return live, ctx.Err()
			}
			return live, errRead
		}
	}
}
