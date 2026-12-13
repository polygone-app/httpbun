// Package sdktests drives the fake LLM with the platform's Anthropic SDK (anthropic-sdk-go, the version
// ai-gateway-api pins), against the real router. Its own module keeps the SDK out of httpbun's go.mod.
package sdktests

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sharat87/httpbun/server"
	"github.com/sharat87/httpbun/server/spec"
)

func client(t *testing.T) anthropic.Client {
	t.Helper()
	ts := httptest.NewServer(server.New(spec.Spec{LLMScripts: "../routes/llm/fake/testdata/scripts"}))
	t.Cleanup(ts.Close)
	return anthropic.NewClient(
		option.WithoutEnvironmentDefaults(),
		option.WithBaseURL(ts.URL+"/llm/"),
		option.WithAPIKey("fake"),
		option.WithMaxRetries(0),
		option.WithHeader("x-polygone-task", "chat"),
	)
}

// The scripted loop's two turns, through Messages.New and Messages.NewStreaming: the accumulated stream equals the
// answer, and the tool_use input parses as JSON.
func TestScriptedLoop(t *testing.T) {
	c := client(t)
	ctx := context.Background()
	params := anthropic.MessageNewParams{
		Model:     "fake-echo",
		MaxTokens: 100,
		Messages:  []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock("do it e2e:loop"))},
		Tools: []anthropic.ToolUnionParam{{OfTool: &anthropic.ToolParam{
			Name: "lookup", InputSchema: anthropic.ToolInputSchemaParam{Properties: map[string]any{}},
		}}},
	}

	for turn := range 2 {
		answer, err := c.Messages.New(ctx, params)
		require.NoError(t, err)

		stream := c.Messages.NewStreaming(ctx, params)
		var streamed anthropic.Message
		for stream.Next() {
			require.NoError(t, streamed.Accumulate(stream.Current()))
		}
		require.NoError(t, stream.Err())

		assert.Equal(t, answer.StopReason, streamed.StopReason)
		assert.Equal(t, answer.Usage.InputTokens, streamed.Usage.InputTokens)
		assert.Equal(t, answer.Usage.OutputTokens, streamed.Usage.OutputTokens)
		require.Len(t, streamed.Content, len(answer.Content))
		for i := range answer.Content {
			assert.Equal(t, answer.Content[i].Type, streamed.Content[i].Type)
			assert.Equal(t, answer.Content[i].Text, streamed.Content[i].Text)
			assert.Equal(t, answer.Content[i].ID, streamed.Content[i].ID)
			if answer.Content[i].Type == "tool_use" {
				assert.JSONEq(t, string(answer.Content[i].Input), string(streamed.Content[i].Input))
			}
		}

		if turn == 0 {
			assert.Equal(t, anthropic.StopReasonToolUse, answer.StopReason)
			tool := answer.Content[1].AsToolUse()
			assert.Equal(t, "lookup", tool.Name)
			var input map[string]any
			require.NoError(t, json.Unmarshal(tool.Input, &input))
			assert.Equal(t, "widgets", input["query"])
			params.Messages = append(params.Messages, answer.ToParam(),
				anthropic.NewUserMessage(anthropic.NewToolResultBlock(tool.ID, `{"count": 3}`, false)))
		} else {
			assert.Equal(t, anthropic.StopReasonEndTurn, answer.StopReason)
			assert.Equal(t, "Found three widgets.", answer.Content[0].Text)
		}
	}
}

// A failure model reaches the SDK as its typed error, with the status, so ai-gateway-api can tell retryable ones.
func TestFailureModels(t *testing.T) {
	c := client(t)
	for model, status := range map[string]int{"fake-429": 429, "fake-5xx": 500, "fake-400": 400} {
		_, err := c.Messages.New(context.Background(), anthropic.MessageNewParams{
			Model: anthropic.Model(model), MaxTokens: 10,
			Messages: []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock("hello"))},
		})
		var apiErr *anthropic.Error
		require.ErrorAs(t, err, &apiErr, model)
		assert.Equal(t, status, apiErr.StatusCode, model)
	}
}
