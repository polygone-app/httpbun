package fake

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/sharat87/httpbun/c"
	"github.com/sharat87/httpbun/ex"
	"github.com/sharat87/httpbun/response"
)

type anthropicRequest struct {
	Model    string          `json:"model"`
	System   json.RawMessage `json:"system"`
	Messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
	Tools  []json.RawMessage `json:"tools"`
	Stream bool              `json:"stream"`
}

type anthropicBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	Thinking  string          `json:"thinking"`
	Signature string          `json:"signature"`
	Data      string          `json:"data"`
}

// Anthropic answers a Messages API request (POST /llm/v1/messages).
func Anthropic(ex *ex.Exchange) response.Response {
	f := from(ex)
	body, errResp := readBody(ex, anthropicFormat)
	if errResp != nil {
		return *errResp
	}
	var wire anthropicRequest
	if err := json.Unmarshal(body, &wire); err != nil {
		return errorResponse(anthropicFormat, http.StatusBadRequest, "invalid JSON in request body: "+err.Error(), nil)
	}
	req, err := decodeAnthropic(ex, wire)
	if err != nil {
		return errorResponse(anthropicFormat, http.StatusBadRequest, err.Error(), nil)
	}
	answer, failure := f.decide(req)
	if failure != nil {
		return f.failed(ex, anthropicFormat, failure)
	}
	if resp := prepare(ex, anthropicFormat, answer, wire.Stream); resp != nil {
		return *resp
	}
	if wire.Stream {
		return f.anthropicStream(req, answer)
	}
	return response.Response{
		Header: http.Header{c.ContentType: []string{c.ApplicationJSON}},
		Body:   anthropicMessage(req, answer, answer.Blocks, answer.Stop, answer.Usage.Output),
	}
}

func decodeAnthropic(ex *ex.Exchange, wire anthropicRequest) (Request, error) {
	req := newRequest(ex, anthropicFormat, wire.Model)
	size := len(wire.System)
	for _, message := range wire.Messages {
		size += len(message.Content)
		blocks, err := anthropicContent(message.Content)
		if err != nil {
			return Request{}, err
		}
		req.Messages = append(req.Messages, Message{Role: message.Role, Content: blocks})
	}
	for _, raw := range wire.Tools {
		size += len(raw)
		var tool struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(raw, &tool); err != nil {
			return Request{}, err
		}
		req.Tools = append(req.Tools, tool.Name)
	}
	req.InputTokens = tokens(size)
	return req, nil
}

// anthropicContent is a message's content, a string or blocks. A tool_result's content is a string or text blocks.
func anthropicContent(raw json.RawMessage) ([]Block, error) {
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return []Block{{Type: "text", Text: text}}, nil
	}
	var wire []anthropicBlock
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, err
	}
	blocks := make([]Block, 0, len(wire))
	for _, b := range wire {
		block := Block{Type: b.Type, Text: b.Text, ID: b.ID, Name: b.Name, InputJSON: b.Input, ToolUseID: b.ToolUseID,
			Thinking: b.Thinking, Signature: b.Signature, Data: b.Data}
		if len(b.Content) > 0 {
			inner, err := anthropicContent(b.Content)
			if err != nil {
				return nil, err
			}
			var parts []string
			for _, item := range inner {
				parts = append(parts, item.Text)
			}
			block.Content = strings.Join(parts, "")
		}
		blocks = append(blocks, block)
	}
	return blocks, nil
}

// anthropicBlockJSON is a block as the Messages API answers it.
func anthropicBlockJSON(block Block) map[string]any {
	switch block.Type {
	case "tool_use":
		return map[string]any{"type": "tool_use", "id": block.ID, "name": block.Name, "input": block.InputJSON}
	case "thinking":
		return map[string]any{"type": "thinking", "thinking": block.Thinking, "signature": block.Signature}
	case "redacted_thinking":
		return map[string]any{"type": "redacted_thinking", "data": block.Data}
	}
	return map[string]any{"type": block.Type, "text": block.Text}
}

func anthropicUsage(usage Usage, output int) map[string]any {
	return map[string]any{
		"input_tokens":                usage.Input,
		"output_tokens":               output,
		"cache_read_input_tokens":     usage.CacheRead,
		"cache_creation_input_tokens": usage.CacheCreation,
	}
}

func anthropicMessage(req Request, answer Answer, blocks []Block, stop any, output int) map[string]any {
	content := make([]any, 0, len(blocks))
	for _, block := range blocks {
		content = append(content, anthropicBlockJSON(block))
	}
	return map[string]any{
		"id":            messageID("msg_fake_"),
		"type":          "message",
		"role":          "assistant",
		"model":         req.Model,
		"content":       content,
		"stop_reason":   stop,
		"stop_sequence": nil,
		"usage":         anthropicUsage(answer.Usage, output),
	}
}

// anthropicStream sends the answer as the Messages API streams: each text block word by word, a thinking block's text
// and signature whole, a tool_use's input as one input_json_delta. fake-slow waits the slow step before each word.
func (f *Fake) anthropicStream(req Request, answer Answer) response.Response {
	return response.Response{
		Header: sseHeader(),
		Writer: func(w response.BodyWriter) {
			send := func(event string, data map[string]any) {
				data["type"] = event
				raw, _ := json.Marshal(data)
				_ = w.Write("event: " + event + "\ndata: " + string(raw) + "\n\n")
			}
			send("message_start", map[string]any{"message": anthropicMessage(req, answer, nil, nil, 1)})
			for index, block := range answer.Blocks {
				start := anthropicBlockJSON(block)
				switch block.Type {
				case "text":
					start["text"] = ""
				case "thinking":
					start["thinking"], start["signature"] = "", ""
				case "tool_use":
					start["input"] = map[string]any{}
				}
				send("content_block_start", map[string]any{"index": index, "content_block": start})
				delta := func(d map[string]any) {
					send("content_block_delta", map[string]any{"index": index, "delta": d})
				}
				switch block.Type {
				case "text":
					for _, piece := range words(block.Text) {
						if answer.Slow && !w.Sleep(f.slowStep) {
							return
						}
						delta(map[string]any{"type": "text_delta", "text": piece})
					}
				case "thinking":
					delta(map[string]any{"type": "thinking_delta", "thinking": block.Thinking})
					delta(map[string]any{"type": "signature_delta", "signature": block.Signature})
				case "tool_use":
					delta(map[string]any{"type": "input_json_delta", "partial_json": string(block.InputJSON)})
				}
				send("content_block_stop", map[string]any{"index": index})
			}
			send("message_delta", map[string]any{
				"delta": map[string]any{"stop_reason": answer.Stop, "stop_sequence": nil},
				"usage": map[string]any{"output_tokens": answer.Usage.Output},
			})
			send("message_stop", map[string]any{})
		},
	}
}
