package api_tests

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sharat87/httpbun/server/spec"
)

// The fake LLM's synthetic scripts, see routes/llm/fake.
const fakeScripts = "../routes/llm/fake/testdata/scripts"

func fakeSpec() spec.Spec {
	return spec.Spec{LLMScripts: fakeScripts, LLMSlowStep: 10 * time.Millisecond, LLMTimeoutHold: 50 * time.Millisecond}
}

func fakeServer(t *testing.T) *TestServer {
	return NewServer(t, fakeSpec())
}

// fakeCall posts body to path with the task header, when not empty, and decodes the JSON answer.
func fakeCall(t *testing.T, s *TestServer, path, task string, body any) (http.Response, map[string]any, string) {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	headers := map[string][]string{}
	if task != "" {
		headers["X-Polygone-Task"] = []string{task}
	}
	resp, text := s.Exec(t, R{Method: http.MethodPost, Path: path, Body: string(raw), Headers: headers})
	var decoded map[string]any
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		require.NoError(t, json.Unmarshal([]byte(text), &decoded), "body: %s", text)
	}
	return resp, decoded, text
}

func messages(model string, turns ...map[string]any) map[string]any {
	return map[string]any{"model": model, "max_tokens": 100, "messages": turns}
}

func user(content any) map[string]any {
	return map[string]any{"role": "user", "content": content}
}

func assistant(content any) map[string]any {
	return map[string]any{"role": "assistant", "content": content}
}

func toolResult(id string, content any) map[string]any {
	return user([]any{map[string]any{"type": "tool_result", "tool_use_id": id, "content": content}})
}

// firstText is the text of the answer's first text block.
func firstText(t *testing.T, answer map[string]any) string {
	t.Helper()
	for _, block := range answer["content"].([]any) {
		if block := block.(map[string]any); block["type"] == "text" {
			return block["text"].(string)
		}
	}
	t.Fatalf("no text block in %v", answer)
	return ""
}

func errorType(answer map[string]any) any {
	return answer["error"].(map[string]any)["type"]
}

type sseEvent struct {
	name string
	data map[string]any
}

// parseSSE reads `event:` and `data:` lines; a bare `data: [DONE]` is left out.
func parseSSE(t *testing.T, text string) []sseEvent {
	t.Helper()
	var events []sseEvent
	var name string
	scanner := bufio.NewScanner(strings.NewReader(text))
	scanner.Buffer(make([]byte, 1<<20), 1<<20)
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			name = strings.TrimPrefix(line, "event: ")
		case line == "data: [DONE]":
		case strings.HasPrefix(line, "data: "):
			var data map[string]any
			require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &data), "line: %s", line)
			events = append(events, sseEvent{name: name, data: data})
			name = ""
		}
	}
	return events
}

func TestFakeOffKeepsUpstream(t *testing.T) {
	// No --llm-scripts: upstream's placeholder, whatever the model and header.
	resp, answer, _ := fakeCall(t, defaultServer, "llm/v1/messages", "chat", messages("fake-429", user("e2e:loop")))
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, firstText(t, answer), "mock Anthropic messages API response from httpbun")
}

func TestFakeScriptedLoop(t *testing.T) {
	s := fakeServer(t)
	toolTurn := assistant([]any{map[string]any{"type": "tool_use", "id": "toolu_loop_1", "name": "lookup", "input": map[string]any{}}})
	result := toolResult("toolu_loop_1", "[]")

	resp, answer, _ := fakeCall(t, s, "llm/v1/messages", "chat", messages("fake-echo", user("do it e2e:loop")))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "tool_use", answer["stop_reason"])
	content := answer["content"].([]any)
	require.Len(t, content, 2)
	assert.Equal(t, map[string]any{"type": "text", "text": "I will look it up."}, content[0])
	assert.Equal(t, map[string]any{
		"type": "tool_use", "id": "toolu_loop_1", "name": "lookup",
		"input": map[string]any{"query": "widgets", "limit": float64(3)},
	}, content[1])

	_, answer, _ = fakeCall(t, s, "llm/v1/messages", "chat", messages("fake-echo", user("do it e2e:loop"), toolTurn, result))
	assert.Equal(t, "end_turn", answer["stop_reason"])
	assert.Equal(t, "Found three widgets.", firstText(t, answer))

	// Past the last turn: the last turn.
	long := []map[string]any{user("do it e2e:loop")}
	for range 5 {
		long = append(long, toolTurn, result)
	}
	_, answer, _ = fakeCall(t, s, "llm/v1/messages", "chat", messages("fake-echo", long...))
	assert.Equal(t, "Found three widgets.", firstText(t, answer))
}

func TestFakeMarkerInToolResult(t *testing.T) {
	s := fakeServer(t)
	for name, content := range map[string]any{
		"string": "e2e:loop",
		"blocks": []any{map[string]any{"type": "text", "text": "see e2e:loop"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, answer, _ := fakeCall(t, s, "llm/v1/messages", "chat", messages("fake-echo", toolResult("toolu_x", content)))
			assert.Equal(t, "I will look it up.", firstText(t, answer))
		})
	}
}

func TestFakeMarkerBeatsModel(t *testing.T) {
	resp, answer, _ := fakeCall(t, fakeServer(t), "llm/v1/messages", "chat", messages("fake-429", user("e2e:loop")))
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "tool_use", answer["stop_reason"])
}

func TestFakeMissingScript(t *testing.T) {
	const sentinel = "SENTINEL-user-text-7"
	resp, answer, text := fakeCall(t, fakeServer(t), "llm/v1/messages", "chat",
		messages("fake-echo", user(sentinel+" e2e:no-such-script")))
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Equal(t, "error", answer["type"])
	assert.Equal(t, "invalid_request_error", errorType(answer))
	assert.Contains(t, text, "no-such-script")
	assert.NotContains(t, text, sentinel)
}

func TestFakeTaskScoping(t *testing.T) {
	s := fakeServer(t)
	_, answer, _ := fakeCall(t, s, "llm/v1/messages", "beta", messages("fake-echo", user("e2e:same")))
	assert.Equal(t, "beta answer", firstText(t, answer))

	// Header names are case-insensitive.
	raw, _ := json.Marshal(messages("fake-echo", user("e2e:same")))
	_, text := s.Exec(t, R{Method: http.MethodPost, Path: "llm/v1/messages", Body: string(raw),
		Headers: map[string][]string{"x-polygone-task": {"alpha"}}})
	assert.Contains(t, text, "alpha answer")

	// A marker is never matched across tasks.
	resp, answer, _ := fakeCall(t, s, "llm/v1/messages", "alpha", messages("fake-echo", user("e2e:only-beta")))
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Equal(t, "invalid_request_error", errorType(answer))
}

func TestFakeNoTaskHeader(t *testing.T) {
	s := fakeServer(t)
	for name, text := range map[string]string{
		"marker":         "e2e:same",
		"inputs_contain": `{"prefix":"data.amount > 0"}`,
	} {
		t.Run(name, func(t *testing.T) {
			resp, answer, body := fakeCall(t, s, "llm/v1/messages", "", messages("fake-echo", user(text)))
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
			assert.Equal(t, "invalid_request_error", errorType(answer))
			assert.Contains(t, body, "no x-polygone-task header")
		})
	}

	resp, answer, _ := fakeCall(t, s, "llm/v1/messages", "", messages("fake-echo", user("hello")))
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "fake answer", firstText(t, answer))

	for _, task := range []string{"../etc", "Chat", "", "-chat"} {
		raw, _ := json.Marshal(messages("fake-echo", user("hello")))
		resp, _ := s.Exec(t, R{Method: http.MethodPost, Path: "llm/v1/messages", Body: string(raw),
			Headers: map[string][]string{"X-Polygone-Task": {task}}})
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, "task %q", task)
	}
}

func TestFakeInputsContain(t *testing.T) {
	s := fakeServer(t)
	// Both match; match-a is first by name. Its inputs_contain has a literal `>`.
	_, answer, _ := fakeCall(t, s, "llm/v1/messages", "chat", messages("fake-echo", user(`{"prefix":"data.amount > 0 && "}`)))
	assert.Equal(t, "from match-a", firstText(t, answer))

	_, answer, _ = fakeCall(t, s, "llm/v1/messages", "chat", messages("fake-echo", user(`data.amount`)))
	assert.Equal(t, "from match-b", firstText(t, answer))

	// Another task's scripts are not consulted.
	_, answer, _ = fakeCall(t, s, "llm/v1/messages", "alpha", messages("fake-echo", user(`data.amount`)))
	assert.Equal(t, "fake answer to alpha", firstText(t, answer))
}

func TestFakeReference(t *testing.T) {
	s := fakeServer(t)
	created := assistant([]any{map[string]any{"type": "tool_use", "id": "toolu_ref_1", "name": "create", "input": map[string]any{}}})
	call := func(result string) (http.Response, map[string]any, string) {
		return fakeCall(t, s, "llm/v1/messages", "chat",
			messages("fake-echo", user("e2e:reference"), created, toolResult("toolu_ref_1", result)))
	}

	resp, _, text := call(`{"id": 12345678901234567890, "meta": {"owner": "ana"}}`)
	require.Equal(t, http.StatusOK, resp.StatusCode, text)
	// The number keeps its digits: decoded with UseNumber, never through a float64.
	assert.Contains(t, text, `"id": 12345678901234567890,`)
	var answer struct {
		Content []struct {
			Input map[string]any `json:"input"`
		} `json:"content"`
	}
	require.NoError(t, json.Unmarshal([]byte(text), &answer))
	assert.Equal(t, []any{"ana"}, answer.Content[0].Input["nested"])
	assert.Equal(t, "{{result:toolu_ref_1.id}} tail", answer.Content[0].Input["literal"])

	for name, result := range map[string]string{
		"not JSON":     "not json",
		"missing path": `{"meta": {}}`,
	} {
		t.Run(name, func(t *testing.T) {
			resp, answer, _ := call(result)
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
			assert.Equal(t, "invalid_request_error", errorType(answer))
		})
	}
	t.Run("missing result", func(t *testing.T) {
		resp, _, _ := fakeCall(t, s, "llm/v1/messages", "chat",
			messages("fake-echo", user("e2e:reference"), created, toolResult("toolu_other", `{"id": 1}`)))
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	})
}

func TestFakeStopReason(t *testing.T) {
	s := fakeServer(t)
	_, answer, _ := fakeCall(t, s, "llm/v1/messages", "chat", messages("fake-echo", user("e2e:inferred")))
	assert.Equal(t, "tool_use", answer["stop_reason"])
	_, answer, _ = fakeCall(t, s, "llm/v1/messages", "chat", messages("fake-echo", user("e2e:written-stop")))
	assert.Equal(t, "end_turn", answer["stop_reason"])
	// A scripted tool_use with no input sends `{}`, which every client parses.
	assert.Equal(t, map[string]any{}, answer["content"].([]any)[0].(map[string]any)["input"])
}

func TestFakeFailureModels(t *testing.T) {
	s := fakeServer(t)
	cases := []struct {
		model     string
		status    int
		anthropic string
		openAI    string
	}{
		{"fake-429", http.StatusTooManyRequests, "rate_limit_error", "rate_limit_exceeded"},
		{"fake-5xx", http.StatusInternalServerError, "api_error", "server_error"},
		{"fake-400", http.StatusBadRequest, "invalid_request_error", "invalid_request_error"},
		{"fake-timeout", http.StatusGatewayTimeout, "timeout_error", "server_error"},
		{"no-such-model", http.StatusNotFound, "not_found_error", "invalid_request_error"},
		{"fake-script", http.StatusBadRequest, "invalid_request_error", "invalid_request_error"},
	}
	for _, tc := range cases {
		for _, stream := range []bool{false, true} {
			t.Run(tc.model, func(t *testing.T) {
				body := messages(tc.model, user("hello"))
				body["stream"] = stream
				resp, answer, _ := fakeCall(t, s, "llm/v1/messages", "chat", body)
				assert.Equal(t, tc.status, resp.StatusCode)
				// The error comes before any SSE byte, so the caller can fall back.
				assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
				assert.Equal(t, "error", answer["type"])
				assert.Equal(t, tc.anthropic, errorType(answer))

				resp, answer, _ = fakeCall(t, s, "llm/v1/chat/completions", "chat", body)
				assert.Equal(t, tc.status, resp.StatusCode)
				assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
				assert.Equal(t, tc.openAI, errorType(answer))

				if tc.status == http.StatusTooManyRequests {
					assert.Equal(t, "1", resp.Header.Get("Retry-After"))
				} else {
					assert.Empty(t, resp.Header.Get("Retry-After"))
				}
			})
		}
	}
}

func TestFakeRetryAfterConfigured(t *testing.T) {
	config := fakeSpec()
	config.LLMRetryAfter = 7
	resp, _, _ := fakeCall(t, NewServer(t, config), "llm/v1/messages", "", messages("fake-429", user("hello")))
	assert.Equal(t, "7", resp.Header.Get("Retry-After"))
}

func TestFakeTimeoutReleasesSlotOnCancel(t *testing.T) {
	config := fakeSpec()
	config.MaxLongRequests = 1
	config.LLMTimeoutHold = time.Minute
	s := NewServer(t, config)

	raw, _ := json.Marshal(messages("fake-timeout", user("hello")))
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, BaseURL+"llm/v1/messages", bytes.NewReader(raw))
	require.NoError(t, err)
	_, err = s.client.Do(req)
	require.Error(t, err, "the hold sends nothing until the client leaves")
	assert.True(t, errors.Is(err, context.DeadlineExceeded), "%v", err)

	// The cancelled hold freed the only long slot: a stream is served, after the handler has returned.
	stream := messages("fake-echo", user("hello"))
	stream["stream"] = true
	body, _ := json.Marshal(stream)
	deadline := time.Now().Add(2 * time.Second)
	for {
		resp, _ := s.Exec(t, R{Method: http.MethodPost, Path: "llm/v1/messages", Body: string(body)})
		if resp.StatusCode == http.StatusOK || time.Now().After(deadline) {
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestFakeTimeoutAnswers504AfterHold(t *testing.T) {
	start := time.Now()
	resp, answer, _ := fakeCall(t, fakeServer(t), "llm/v1/messages", "", messages("fake-timeout", user("hello")))
	assert.Equal(t, http.StatusGatewayTimeout, resp.StatusCode)
	assert.Equal(t, "timeout_error", errorType(answer))
	assert.GreaterOrEqual(t, time.Since(start), 50*time.Millisecond)
}

func TestFakeSlow(t *testing.T) {
	s := fakeServer(t)
	body := messages("fake-slow", user("hello"))
	body["stream"] = true
	start := time.Now()
	resp, _, text := fakeCall(t, s, "llm/v1/messages", "", body)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var deltas []string
	for _, event := range parseSSE(t, text) {
		if event.name == "content_block_delta" {
			deltas = append(deltas, event.data["delta"].(map[string]any)["text"].(string))
		}
	}
	require.Len(t, deltas, 20)
	for _, delta := range deltas[:19] {
		assert.Equal(t, "tick ", delta)
	}
	assert.Equal(t, "tick", deltas[19])
	assert.GreaterOrEqual(t, time.Since(start), 20*10*time.Millisecond, "a step before each word")

	// Not streamed: the whole text, at once.
	start = time.Now()
	_, answer, _ := fakeCall(t, s, "llm/v1/messages", "", messages("fake-slow", user("hello")))
	assert.Equal(t, strings.TrimSpace(strings.Repeat("tick ", 20)), firstText(t, answer))
	assert.Less(t, time.Since(start), 20*10*time.Millisecond)
}

func TestFakeModels(t *testing.T) {
	s := fakeServer(t)
	_, answer, _ := fakeCall(t, s, "llm/v1/messages", "cel-describe", messages("fake-echo", user("hello")))
	assert.Equal(t, "fake answer to cel-describe", firstText(t, answer))
	assert.Equal(t, "end_turn", answer["stop_reason"])

	tools := messages("fake-tool", user("hello"))
	tools["tools"] = []any{map[string]any{"name": "a", "input_schema": map[string]any{}}, map[string]any{"name": "b", "input_schema": map[string]any{}}}
	_, answer, _ = fakeCall(t, s, "llm/v1/messages", "", tools)
	assert.Equal(t, "tool_use", answer["stop_reason"])
	assert.Equal(t, map[string]any{"type": "tool_use", "id": "toolu_fake_1", "name": "a", "input": map[string]any{}},
		answer["content"].([]any)[0])

	_, answer, _ = fakeCall(t, s, "llm/v1/messages", "", messages("fake-tool", user("hello")))
	assert.Equal(t, "fake answer", firstText(t, answer))
}

func TestFakeHeaders(t *testing.T) {
	const secret = "SENTINEL-header-value"
	raw, _ := json.Marshal(messages("fake-headers", user("hello")))
	_, text := fakeServer(t).Exec(t, R{Method: http.MethodPost, Path: "llm/v1/messages", Body: string(raw),
		Headers: map[string][]string{"X-Polygone-Task": {"chat"}, "Authorization": {"Bearer " + secret}, "X-Api-Key": {secret}}})
	var answer map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &answer))
	names := strings.Split(firstText(t, answer), "\n")
	assert.Contains(t, names, "x-polygone-task")
	assert.Contains(t, names, "authorization")
	assert.Contains(t, names, "x-api-key")
	assert.IsNonDecreasing(t, names)
	assert.NotContains(t, text, secret)
}

func TestFakeThink(t *testing.T) {
	s := fakeServer(t)
	tools := func(turns ...map[string]any) map[string]any {
		body := messages("fake-think", turns...)
		body["tools"] = []any{map[string]any{"name": "list", "input_schema": map[string]any{}}}
		return body
	}
	_, answer, _ := fakeCall(t, s, "llm/v1/messages", "", tools(user("hello")))
	content := answer["content"].([]any)
	require.Len(t, content, 2)
	assert.Equal(t, map[string]any{"type": "thinking", "thinking": "fake reasoning", "signature": "fake-sig-1"}, content[0])
	assert.Equal(t, "tool_use", answer["stop_reason"])

	result := toolResult("toolu_fake_1", "[]")
	resp, _, _ := fakeCall(t, s, "llm/v1/messages", "", tools(user("hello"), assistant(content), result))
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	resp, _, _ = fakeCall(t, s, "llm/v1/messages", "", tools(user("hello"), assistant(content[1:]), result))
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode, "the thinking block was not echoed back")
}

func TestFakeUsage(t *testing.T) {
	s := fakeServer(t)
	body := `{"model":"fake-echo","system":"sys","messages":[{"role":"user","content":"hello"}],"tools":[{"name":"a","input_schema":{}}]}`
	for range 2 {
		_, text := s.Exec(t, R{Method: http.MethodPost, Path: "llm/v1/messages", Body: body})
		var answer struct {
			Usage map[string]int `json:"usage"`
		}
		require.NoError(t, json.Unmarshal([]byte(text), &answer))
		// (len(`"sys"`) + len(`"hello"`) + len(`{"name":"a","input_schema":{}}`)) / 4 = 42 / 4.
		assert.Equal(t, 10, answer.Usage["input_tokens"])
		// len(`[{"type":"text","text":"fake answer"}]`) / 4 = 38 / 4.
		assert.Equal(t, 9, answer.Usage["output_tokens"])
	}

	_, answer, _ := fakeCall(t, s, "llm/v1/messages", "chat", messages("fake-echo", user("e2e:cached")))
	assert.Equal(t, map[string]any{
		"input_tokens": float64(1000), "output_tokens": float64(10),
		"cache_read_input_tokens": float64(800), "cache_creation_input_tokens": float64(50),
	}, answer["usage"])
}

func TestFakeDelay(t *testing.T) {
	start := time.Now()
	_, answer, _ := fakeCall(t, fakeServer(t), "llm/v1/messages", "chat", messages("fake-echo", user("e2e:delayed")))
	assert.Equal(t, "late", firstText(t, answer))
	assert.GreaterOrEqual(t, time.Since(start), 20*time.Millisecond)
}

func TestFakeAnthropicStream(t *testing.T) {
	s := fakeServer(t)
	body := messages("fake-echo", user("e2e:loop"))
	body["stream"] = true
	resp, _, text := fakeCall(t, s, "llm/v1/messages", "chat", body)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var names []string
	var partial string
	events := parseSSE(t, text)
	for _, event := range events {
		names = append(names, event.name)
		if delta, ok := event.data["delta"].(map[string]any); ok && delta["type"] == "input_json_delta" {
			partial += delta["partial_json"].(string)
		}
	}
	assert.Equal(t, []string{
		"message_start",
		"content_block_start", "content_block_delta", "content_block_delta", "content_block_delta", "content_block_delta", "content_block_delta", "content_block_stop",
		"content_block_start", "content_block_delta", "content_block_stop",
		"message_delta", "message_stop",
	}, names)
	assert.JSONEq(t, `{"query":"widgets","limit":3}`, partial)
	last := events[len(events)-2].data
	assert.Equal(t, "tool_use", last["delta"].(map[string]any)["stop_reason"])

	// Reasoning blocks go whole, with their signature.
	body = messages("fake-echo", user("e2e:thinking"))
	body["stream"] = true
	_, _, text = fakeCall(t, s, "llm/v1/messages", "chat", body)
	var deltaTypes []string
	for _, event := range parseSSE(t, text) {
		if delta, ok := event.data["delta"].(map[string]any); ok && event.name == "content_block_delta" {
			deltaTypes = append(deltaTypes, delta["type"].(string))
		}
	}
	assert.Equal(t, []string{"thinking_delta", "signature_delta", "text_delta"}, deltaTypes)
}

func TestFakeOpenAILoop(t *testing.T) {
	s := fakeServer(t)
	resp, answer, _ := fakeCall(t, s, "llm/v1/chat/completions", "chat", messages("fake-echo", user("do it e2e:loop")))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	choice := answer["choices"].([]any)[0].(map[string]any)
	assert.Equal(t, "tool_calls", choice["finish_reason"])
	message := choice["message"].(map[string]any)
	assert.Equal(t, "I will look it up.", message["content"])
	call := message["tool_calls"].([]any)[0].(map[string]any)
	assert.Equal(t, "toolu_loop_1", call["id"])
	assert.Equal(t, "function", call["type"])
	function := call["function"].(map[string]any)
	assert.Equal(t, "lookup", function["name"])
	assert.JSONEq(t, `{"query":"widgets","limit":3}`, function["arguments"].(string), "arguments are a JSON string")

	// Turn 1: the assistant's tool call and the tool's result.
	turns := []map[string]any{
		user("do it e2e:loop"),
		{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": "toolu_loop_1", "type": "function",
			"function": map[string]any{"name": "lookup", "arguments": "{}"}}}},
		{"role": "tool", "tool_call_id": "toolu_loop_1", "content": "[]"},
	}
	_, answer, _ = fakeCall(t, s, "llm/v1/chat/completions", "chat", messages("fake-echo", turns...))
	choice = answer["choices"].([]any)[0].(map[string]any)
	assert.Equal(t, "stop", choice["finish_reason"])
	assert.Equal(t, "Found three widgets.", choice["message"].(map[string]any)["content"])

	// A marker in a tool message picks the script too; fake-tool answers call_fake_1.
	_, answer, _ = fakeCall(t, s, "llm/v1/chat/completions", "chat", messages("fake-echo",
		map[string]any{"role": "tool", "tool_call_id": "x", "content": "e2e:loop"}))
	assert.Equal(t, "tool_calls", answer["choices"].([]any)[0].(map[string]any)["finish_reason"])

	tools := messages("fake-tool", user("hello"))
	tools["tools"] = []any{map[string]any{"type": "function", "function": map[string]any{"name": "a", "parameters": map[string]any{}}}}
	_, answer, _ = fakeCall(t, s, "llm/v1/chat/completions", "", tools)
	call = answer["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)
	assert.Equal(t, "call_fake_1", call["id"])
	assert.Equal(t, "{}", call["function"].(map[string]any)["arguments"])
}

func TestFakeOpenAIStream(t *testing.T) {
	s := fakeServer(t)
	for _, includeUsage := range []bool{false, true} {
		body := messages("fake-echo", user("e2e:loop"))
		body["stream"] = true
		if includeUsage {
			body["stream_options"] = map[string]any{"include_usage": true}
		}
		resp, _, text := fakeCall(t, s, "llm/v1/chat/completions", "chat", body)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.True(t, strings.HasSuffix(text, "data: [DONE]\n\n"))
		var content, finish string
		var calls, usages int
		for _, event := range parseSSE(t, text) {
			if usage, ok := event.data["usage"].(map[string]any); ok {
				usages++
				assert.Empty(t, event.data["choices"])
				assert.NotZero(t, usage["prompt_tokens"])
			}
			for _, raw := range event.data["choices"].([]any) {
				choice := raw.(map[string]any)
				delta := choice["delta"].(map[string]any)
				if text, ok := delta["content"].(string); ok {
					content += text
				}
				if toolCalls, ok := delta["tool_calls"].([]any); ok {
					calls += len(toolCalls)
					assert.Equal(t, float64(0), toolCalls[0].(map[string]any)["index"])
				}
				if reason, ok := choice["finish_reason"].(string); ok {
					finish = reason
				}
			}
		}
		assert.Equal(t, "I will look it up.", content)
		assert.Equal(t, 1, calls)
		assert.Equal(t, "tool_calls", finish)
		if includeUsage {
			assert.Equal(t, 1, usages)
		} else {
			assert.Zero(t, usages)
		}
	}
}

func TestFakeOpenAIThinkIsAnthropicOnly(t *testing.T) {
	resp, _, _ := fakeCall(t, fakeServer(t), "llm/v1/chat/completions", "", messages("fake-think", user("hello")))
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

// lockedBuffer is a log sink the server writes to from its handler goroutines.
type lockedBuffer struct {
	ch chan struct{}
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.ch <- struct{}{}
	defer func() { <-l.ch }()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.ch <- struct{}{}
	defer func() { <-l.ch }()
	return l.b.String()
}

func TestFakeJSONLogsLeaveContentOut(t *testing.T) {
	const sentinel = "sentinel-2367"
	config := fakeSpec()
	config.LogFormat = "json"
	logs := &lockedBuffer{ch: make(chan struct{}, 1)}
	s := NewServerWithLogs(t, config, logs)

	raw, _ := json.Marshal(messages("no-such-model", user(sentinel)))
	resp, _ := s.Exec(t, R{Method: http.MethodPost, Path: "llm/v1/messages?q=" + sentinel, Body: string(raw),
		Headers: map[string][]string{"X-Polygone-Task": {sentinel}}})
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	// The client sets the forwarded-for header: a JSON log line never carries it.
	s.Exec(t, R{Path: "no-such-path?q=" + sentinel, Headers: map[string][]string{"X-Httpbun-Forwarded-For": {"10.9.8.7-" + sentinel}}})

	deadline := time.Now().Add(2 * time.Second)
	for strings.Count(logs.String(), "\n") < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	require.GreaterOrEqual(t, len(lines), 2, "one access line per request")
	for _, line := range lines {
		var record map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &record), "not JSON: %s", line)
		assert.Equal(t, "httpbun", record["service"])
		assert.NotContains(t, line, sentinel)
	}
	assert.Contains(t, logs.String(), `"path":"/llm/v1/messages","status":404`)
}

// TestFakeServerStreamsThroughLogs checks the access log's writer still flushes a stream.
func TestFakeServerStreamsThroughLogs(t *testing.T) {
	config := fakeSpec()
	config.LogFormat = "json"
	s := NewServerWithLogs(t, config, io.Discard)
	body := messages("fake-echo", user("hello"))
	body["stream"] = true
	resp, _, text := fakeCall(t, s, "llm/v1/messages", "", body)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, text, "event: message_stop")
}

// Fake mode serves the LLM routes and /health alone: on the mTLS port, an echo would hand back the caller's
// Authorization header, and a redirect would be an open hop.
func TestFakeModeServesOnlyLLMRoutes(t *testing.T) {
	s := fakeServer(t)
	headers := map[string][]string{"Authorization": {"Bearer secret"}}
	for _, path := range []string{"headers", "anything", "redirect-to?url=https://example.com", "get", "info", ""} {
		resp, body := s.Exec(t, R{Path: path, Headers: headers})
		assert.Equal(t, http.StatusNotFound, resp.StatusCode, path)
		assert.NotContains(t, body, "secret", path)

		resp, _ = ExecRequest(t, R{Path: path, Headers: headers})
		assert.NotEqual(t, http.StatusNotFound, resp.StatusCode, "%s without fake mode", path)
	}
	resp, _ := s.Exec(t, R{Path: "health"})
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	for _, path := range []string{"llm/v1/messages", "llm/messages", "llm/v1/chat/completions", "llm/chat/completions"} {
		resp, _ := s.Exec(t, R{Method: http.MethodPost, Path: path, Body: `{"model":"fake-echo","messages":[{"role":"user","content":"hi"}]}`})
		assert.Equal(t, http.StatusOK, resp.StatusCode, path)
	}
}
