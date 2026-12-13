package fake

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/sharat87/httpbun/c"
	"github.com/sharat87/httpbun/ex"
	"github.com/sharat87/httpbun/response"
	"github.com/sharat87/httpbun/util"
)

// maxBodySize is the /llm body limit, as upstream's: requests carry whole conversations.
const maxBodySize = 1 << 20

// errorBody is an error in a wire format: Anthropic's `{"type":"error","error":{...}}`, or OpenAI's `{"error":{...}}`.
func errorBody(f format, status int, message string) map[string]any {
	if f == openAIFormat {
		return map[string]any{"error": map[string]any{"type": openAIErrorType(status), "message": message, "code": openAIErrorCode(status)}}
	}
	return map[string]any{"type": "error", "error": map[string]any{"type": anthropicErrorType(status), "message": message}}
}

func anthropicErrorType(status int) string {
	switch status {
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	case http.StatusGatewayTimeout:
		return "timeout_error"
	case http.StatusServiceUnavailable:
		return "overloaded_error"
	case http.StatusRequestEntityTooLarge:
		return "request_too_large"
	}
	if status >= 500 {
		return "api_error"
	}
	return "invalid_request_error"
}

func openAIErrorType(status int) string {
	switch status {
	case http.StatusTooManyRequests:
		return "rate_limit_exceeded"
	}
	if status >= 500 {
		return "server_error"
	}
	return "invalid_request_error"
}

func openAIErrorCode(status int) any {
	switch status {
	case http.StatusNotFound:
		return "model_not_found"
	case http.StatusTooManyRequests:
		return "rate_limit_exceeded"
	}
	return nil
}

func errorResponse(f format, status int, message string, header http.Header) response.Response {
	if header == nil {
		header = http.Header{}
	}
	header.Set(c.ContentType, c.ApplicationJSON)
	return response.Response{Status: status, Header: header, Body: errorBody(f, status, message)}
}

func busy(f format) response.Response {
	resp := response.LongBusy()
	return errorResponse(f, resp.Status, resp.Body.(string), resp.Header)
}

// readBody is the request's body, or a 413 in the wire format.
func readBody(ex *ex.Exchange, f format) ([]byte, *response.Response) {
	body, err := ex.BodyBytesWithLimit(maxBodySize)
	if err != nil {
		resp := errorResponse(f, http.StatusRequestEntityTooLarge, err.Error(), nil)
		return nil, &resp
	}
	return body, nil
}

// failed is a failure's response, sent before any byte of an answer so the caller can fall back. fake-timeout holds
// the request with no byte sent, on a long slot, until the client leaves or the hold passes.
func (f *Fake) failed(ex *ex.Exchange, wire format, failure *Failure) response.Response {
	status := failure.Code.status()
	header := http.Header{}
	switch failure.Code {
	case rateLimited:
		header.Set("Retry-After", strconv.Itoa(f.retryAfter))
	case timeout:
		if !ex.HoldLongSlot() {
			return busy(wire)
		}
		// A client that left gets nothing: whatever is written goes nowhere.
		util.Sleep(ex.Request.Context(), f.timeoutHold)
	}
	return errorResponse(wire, status, failure.Message, header)
}

// prepare waits a scripted turn's delay, on a long slot as streams, or returns the response that ends the request.
func prepare(ex *ex.Exchange, wire format, answer Answer, stream bool) *response.Response {
	if (stream || answer.Delay > 0) && !ex.HoldLongSlot() {
		resp := busy(wire)
		return &resp
	}
	if answer.Delay > 0 && !util.Sleep(ex.Request.Context(), answer.Delay) {
		resp := errorResponse(wire, http.StatusGatewayTimeout, "client went away", nil)
		return &resp
	}
	return nil
}

// words splits text after each space, so the pieces join back into it.
func words(text string) []string {
	return strings.SplitAfter(text, " ")
}

func sseHeader() http.Header {
	return http.Header{c.ContentType: []string{"text/event-stream"}, "Cache-Control": []string{"no-cache"}}
}

// joinedText is the text blocks of an answer, joined.
func joinedText(blocks []Block) (string, bool) {
	var parts []string
	for _, block := range blocks {
		if block.Type == "text" {
			parts = append(parts, block.Text)
		}
	}
	return strings.Join(parts, ""), len(parts) > 0
}

func messageID(prefix string) string {
	return prefix + util.RandomString()[:24]
}
