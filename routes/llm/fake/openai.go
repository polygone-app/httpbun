package fake

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/sharat87/httpbun/c"
	"github.com/sharat87/httpbun/ex"
	"github.com/sharat87/httpbun/response"
)

type openAIRequest struct {
	Model    string `json:"model"`
	Messages []struct {
		Role      string          `json:"role"`
		Content   json.RawMessage `json:"content"`
		ToolCalls []struct {
			ID       string `json:"id"`
			Function struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"function"`
		} `json:"tool_calls"`
		ToolCallID string `json:"tool_call_id"`
	} `json:"messages"`
	Tools         []json.RawMessage `json:"tools"`
	Stream        bool              `json:"stream"`
	StreamOptions *struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
}

// OpenAI answers a chat completions request (POST /llm/v1/chat/completions).
func OpenAI(ex *ex.Exchange) response.Response {
	f := from(ex)
	body, errResp := readBody(ex, openAIFormat)
	if errResp != nil {
		return *errResp
	}
	var wire openAIRequest
	if err := json.Unmarshal(body, &wire); err != nil {
		return errorResponse(openAIFormat, http.StatusBadRequest, "invalid JSON in request body: "+err.Error(), nil)
	}
	req, err := decodeOpenAI(ex, wire)
	if err != nil {
		return errorResponse(openAIFormat, http.StatusBadRequest, err.Error(), nil)
	}
	answer, failure := f.decide(req)
	if failure != nil {
		return f.failed(ex, openAIFormat, failure)
	}
	if resp := prepare(ex, openAIFormat, answer, wire.Stream); resp != nil {
		return *resp
	}
	if wire.Stream {
		return f.openAIStream(req, answer, wire.StreamOptions != nil && wire.StreamOptions.IncludeUsage)
	}
	message := map[string]any{"role": "assistant", "content": nil}
	if text, ok := joinedText(answer.Blocks); ok {
		message["content"] = text
	}
	if calls := openAIToolCalls(answer.Blocks, false); len(calls) > 0 {
		message["tool_calls"] = calls
	}
	return response.Response{
		Header: http.Header{c.ContentType: []string{c.ApplicationJSON}},
		Body: map[string]any{
			"id":      messageID("chatcmpl-"),
			"object":  "chat.completion",
			"created": time.Now().Unix(),
			"model":   req.Model,
			"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": finishReason(answer.Stop)}},
			"usage":   openAIUsage(answer.Usage),
		},
	}
}

// decodeOpenAI reads a chat request; a `tool` message is a user turn's tool_result, as in Anthropic's format.
func decodeOpenAI(ex *ex.Exchange, wire openAIRequest) (Request, error) {
	req := newRequest(ex, openAIFormat, wire.Model)
	size := 0
	for _, message := range wire.Messages {
		size += len(message.Content)
		text, err := openAIText(message.Content)
		if err != nil {
			return Request{}, err
		}
		switch message.Role {
		case "tool":
			req.Messages = append(req.Messages, Message{Role: "user", Content: []Block{{Type: "tool_result", ToolUseID: message.ToolCallID, Content: text}}})
		default:
			blocks := []Block{{Type: "text", Text: text}}
			for _, call := range message.ToolCalls {
				blocks = append(blocks, Block{Type: "tool_use", ID: call.ID, Name: call.Function.Name, InputJSON: json.RawMessage(call.Function.Arguments)})
			}
			req.Messages = append(req.Messages, Message{Role: message.Role, Content: blocks})
		}
	}
	for _, raw := range wire.Tools {
		size += len(raw)
		var tool struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		}
		if err := json.Unmarshal(raw, &tool); err != nil {
			return Request{}, err
		}
		req.Tools = append(req.Tools, tool.Function.Name)
	}
	req.InputTokens = tokens(size)
	return req, nil
}

// openAIText is a message's content: a string, null, or text parts.
func openAIText(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text, nil
	}
	var parts []struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		return "", err
	}
	var out []string
	for _, part := range parts {
		out = append(out, part.Text)
	}
	return strings.Join(out, ""), nil
}

// openAIToolCalls is the tool_use blocks as tool_calls, whose arguments are a JSON string. A stream's carry an index.
func openAIToolCalls(blocks []Block, indexed bool) []any {
	var calls []any
	for _, block := range blocks {
		if block.Type != "tool_use" {
			continue
		}
		call := map[string]any{
			"id":       block.ID,
			"type":     "function",
			"function": map[string]any{"name": block.Name, "arguments": string(block.InputJSON)},
		}
		if indexed {
			call["index"] = len(calls)
		}
		calls = append(calls, call)
	}
	return calls
}

func finishReason(stop string) string {
	switch stop {
	case "end_turn", "stop_sequence":
		return "stop"
	case "tool_use":
		return "tool_calls"
	case "max_tokens":
		return "length"
	case "refusal":
		return "content_filter"
	}
	return stop
}

func openAIUsage(usage Usage) map[string]any {
	out := map[string]any{
		"prompt_tokens":     usage.Input,
		"completion_tokens": usage.Output,
		"total_tokens":      usage.Input + usage.Output,
	}
	if usage.CacheRead > 0 {
		out["prompt_tokens_details"] = map[string]any{"cached_tokens": usage.CacheRead}
	}
	return out
}

// openAIStream sends the answer as chat completion chunks: the role, the text word by word, the tool calls, the finish
// reason, and with include_usage a last chunk with the usage and no choices.
func (f *Fake) openAIStream(req Request, answer Answer, includeUsage bool) response.Response {
	return response.Response{
		Header: sseHeader(),
		Writer: func(w response.BodyWriter) {
			id := messageID("chatcmpl-")
			created := time.Now().Unix()
			send := func(choices []any, usage any) {
				chunk := map[string]any{"id": id, "object": "chat.completion.chunk", "created": created, "model": req.Model, "choices": choices}
				if includeUsage {
					chunk["usage"] = usage
				}
				raw, _ := json.Marshal(chunk)
				_ = w.Write("data: " + string(raw) + "\n\n")
			}
			choice := func(delta map[string]any, finish any) []any {
				return []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}
			}
			send(choice(map[string]any{"role": "assistant", "content": ""}, nil), nil)
			if text, ok := joinedText(answer.Blocks); ok {
				for _, piece := range words(text) {
					if answer.Slow && !w.Sleep(f.slowStep) {
						return
					}
					send(choice(map[string]any{"content": piece}, nil), nil)
				}
			}
			if calls := openAIToolCalls(answer.Blocks, true); len(calls) > 0 {
				send(choice(map[string]any{"tool_calls": calls}, nil), nil)
			}
			send(choice(map[string]any{}, finishReason(answer.Stop)), nil)
			if includeUsage {
				send([]any{}, openAIUsage(answer.Usage))
			}
			_ = w.Write("data: [DONE]\n\n")
		},
	}
}
