package fake

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/sharat87/httpbun/ex"
	"github.com/sharat87/httpbun/server/spec"
)

// Fake answers /llm requests from its scripts and the model id.
type Fake struct {
	tasks       map[string]map[string]Script // task -> name -> script
	slowStep    time.Duration
	timeoutHold time.Duration
	retryAfter  int
}

// New loads the scripts of s.LLMScripts. It is nil, with no error, when the flag is not set: fake mode is off.
func New(s spec.Spec) (*Fake, error) {
	if s.LLMScripts == "" {
		return nil, nil
	}
	tasks, err := LoadDir(s.LLMScripts)
	if err != nil {
		return nil, err
	}
	return &Fake{
		tasks:       tasks,
		slowStep:    s.LLMSlowStepOrDefault(),
		timeoutHold: s.LLMTimeoutHoldOrDefault(),
		retryAfter:  s.LLMRetryAfterOrDefault(),
	}, nil
}

type contextKey struct{}

// WithFake is ctx carrying f, which On and the handlers read. The server sets it on every request.
func WithFake(ctx context.Context, f *Fake) context.Context {
	if f == nil {
		return ctx
	}
	return context.WithValue(ctx, contextKey{}, f)
}

func from(ex *ex.Exchange) *Fake {
	f, _ := ex.Request.Context().Value(contextKey{}).(*Fake)
	return f
}

// On tells if the fake answers this request, which is when --llm-scripts is set.
func On(ex *ex.Exchange) bool {
	return from(ex) != nil
}

// TaskHeader names the task, whose `<task>.yaml` holds the scripts a request may pick (ADR 0105, #2373).
const TaskHeader = "X-Polygone-Task"

// Request is a Messages or chat completions request, decoded into what the fake reads.
type Request struct {
	Format   format
	Model    string
	Task     string
	HasTask  bool
	Messages []Message
	Tools    []string
	// HeaderNames are the request's header names, lower case and sorted, for fake-headers.
	HeaderNames []string
	InputTokens int
}

type Message struct {
	Role    string
	Content []Block
}

type format int

const (
	anthropicFormat format = iota
	openAIFormat
)

// Answer is what the fake says, before it is encoded for a wire format.
type Answer struct {
	Blocks []Block
	Stop   string
	Usage  Usage
	// Delay is a script turn's wait before the answer.
	Delay time.Duration
	// Slow streams each word SlowStep apart: fake-slow.
	Slow bool
}

type code int

const (
	invalid code = iota
	notFound
	rateLimited
	serverError
	timeout
)

// Failure is an error answer. Its message names the task, the script or the reference, never the request's content.
type Failure struct {
	Code    code
	Message string
}

func fail(c code, message string, args ...any) *Failure {
	return &Failure{Code: c, Message: fmt.Sprintf(message, args...)}
}

// newRequest reads what both wire formats share: the model, the task header and the header names.
func newRequest(ex *ex.Exchange, f format, model string) Request {
	req := Request{Format: f, Model: model}
	if values := ex.Request.Header.Values(TaskHeader); len(values) > 0 {
		req.Task, req.HasTask = values[0], true
	}
	for name := range ex.Request.Header {
		req.HeaderNames = append(req.HeaderNames, strings.ToLower(name))
	}
	slices.Sort(req.HeaderNames)
	return req
}

// slowPieces is how many words fake-slow answers, one per slow step.
const slowPieces = 20

// thinkSignature is what fake-think signs its reasoning with, and wants back.
const thinkSignature = "fake-sig-1"

// decide is the fake's answer to req. A marker wins over the model, failure models included, so a script can drive
// any alias. Scripts are only ever looked up in the header's task, so two tasks' same-named scripts never collide.
func (f *Fake) decide(req Request) (Answer, *Failure) {
	if req.HasTask && !taskName.MatchString(req.Task) {
		return Answer{}, fail(invalid, "the %s header must match %s", strings.ToLower(TaskHeader), taskName)
	}
	if name, ok := markerName(req); ok {
		if !req.HasTask {
			return Answer{}, fail(invalid, "no %s header: an e2e marker needs one", strings.ToLower(TaskHeader))
		}
		script, ok := f.tasks[req.Task][name]
		if !ok {
			// Not retryable: a missing script is the test's mistake, and the next try would miss it too.
			return Answer{}, fail(invalid, "task %q has no script %q", req.Task, name)
		}
		return f.scripted(req, name, script)
	}
	if req.HasTask {
		if name, ok := matchingScript(f.tasks[req.Task], req); ok {
			return f.scripted(req, name, f.tasks[req.Task][name])
		}
	} else {
		for _, task := range slices.Sorted(maps.Keys(f.tasks)) {
			if _, ok := matchingScript(f.tasks[task], req); ok {
				return Answer{}, fail(invalid, "no %s header: an inputs_contain match needs one", strings.ToLower(TaskHeader))
			}
		}
	}

	switch req.Model {
	case "fake-echo":
		return f.text(req, "end_turn", echo(req)), nil
	case "fake-tool":
		if len(req.Tools) > 0 {
			id := "toolu_fake_1"
			if req.Format == openAIFormat {
				id = "call_fake_1"
			}
			return f.answer(req, "tool_use", Block{Type: "tool_use", ID: id, Name: req.Tools[0], InputJSON: json.RawMessage(`{}`)}), nil
		}
		return f.text(req, "end_turn", echo(req)), nil
	case "fake-think":
		if req.Format != anthropicFormat {
			return Answer{}, fail(notFound, "fake-think answers only the Anthropic Messages API")
		}
		return f.think(req)
	case "fake-headers":
		return f.text(req, "end_turn", strings.Join(req.HeaderNames, "\n")), nil
	case "fake-slow":
		answer := f.text(req, "end_turn", strings.TrimSpace(strings.Repeat("tick ", slowPieces)))
		answer.Slow = true
		return answer, nil
	case "fake-script":
		return Answer{}, fail(invalid, "fake-script: no script matches")
	case "fake-429":
		return Answer{}, fail(rateLimited, "fake-429: rate limited")
	case "fake-5xx":
		return Answer{}, fail(serverError, "fake-5xx: server error")
	case "fake-timeout":
		return Answer{}, fail(timeout, "fake-timeout: timed out")
	case "fake-400":
		return Answer{}, fail(invalid, "fake-400: invalid request")
	}
	return Answer{}, fail(notFound, "unknown model: the fake answers only its fake-* models")
}

func echo(req Request) string {
	if req.HasTask {
		return "fake answer to " + req.Task
	}
	return "fake answer"
}

// think is fake-think: round 1 answers a thinking block and a tool call; a later round is invalid unless the last
// assistant turn starts with that block, signature unchanged, as the real API refuses a tool loop without it.
func (f *Fake) think(req Request) (Answer, *Failure) {
	thinking := Block{Type: "thinking", Thinking: "fake reasoning", Signature: thinkSignature}
	if assistantTurns(req) == 0 {
		if len(req.Tools) == 0 {
			return f.answer(req, "end_turn", thinking, Block{Type: "text", Text: echo(req)}), nil
		}
		return f.answer(req, "tool_use", thinking, Block{Type: "tool_use", ID: "toolu_fake_1", Name: req.Tools[0], InputJSON: json.RawMessage(`{}`)}), nil
	}
	var last Message
	for _, message := range req.Messages {
		if message.Role == "assistant" {
			last = message
		}
	}
	if len(last.Content) == 0 || last.Content[0].Type != "thinking" || last.Content[0].Signature != thinkSignature {
		return Answer{}, fail(invalid, "fake-think: the last assistant turn must start with its thinking block")
	}
	return f.text(req, "end_turn", echo(req)), nil
}

func (f *Fake) scripted(req Request, name string, script Script) (Answer, *Failure) {
	turn := script.Turns[min(assistantTurns(req), len(script.Turns)-1)]
	results := toolResults(req)
	blocks := make([]Block, 0, len(turn.Content))
	for _, written := range turn.Content {
		block := written
		block.Input = nil
		if written.Input != nil {
			input, err := resolve(written.Input, results)
			if err != nil {
				// The test's mistake, as a missing script: not retryable.
				return Answer{}, fail(invalid, "task %q script %q: %v", req.Task, name, err)
			}
			raw, err := json.Marshal(input)
			if err != nil {
				return Answer{}, fail(invalid, "task %q script %q: input: %v", req.Task, name, err)
			}
			block.InputJSON = raw
		} else if written.Type == "tool_use" {
			block.InputJSON = json.RawMessage(`{}`)
		}
		blocks = append(blocks, block)
	}
	stop := turn.StopReason
	if stop == "" {
		stop = inferredStop(blocks)
	}
	answer := f.answer(req, stop, blocks...)
	answer.Delay, _ = turn.delay() // validated by Load
	if turn.Usage != nil {
		answer.Usage = overridden(answer.Usage, *turn.Usage)
	}
	return answer, nil
}

// inferredStop is tool_use when the turn asks for a tool: a script that forgot stop_reason would otherwise end its tool
// loop without saying so.
func inferredStop(blocks []Block) string {
	for _, block := range blocks {
		if block.Type == "tool_use" {
			return "tool_use"
		}
	}
	return "end_turn"
}

func (f *Fake) text(req Request, stop, text string) Answer {
	return f.answer(req, stop, Block{Type: "text", Text: text})
}

func (f *Fake) answer(req Request, stop string, blocks ...Block) Answer {
	out, _ := json.Marshal(blocks) // blocks of strings and RawMessage: cannot fail
	return Answer{
		Blocks: blocks,
		Stop:   stop,
		Usage:  Usage{Input: req.InputTokens, Output: tokens(len(out))},
	}
}

// overridden is computed with each count the script writes, a zero leaving the computed one.
func overridden(computed, written Usage) Usage {
	if written.Input > 0 {
		computed.Input = written.Input
	}
	if written.Output > 0 {
		computed.Output = written.Output
	}
	computed.CacheRead = written.CacheRead
	computed.CacheCreation = written.CacheCreation
	return computed
}

// tokens is the fake's count: a quarter of the bytes, at least one, as the gateway estimates before a call.
func tokens(size int) int {
	return max(1, size/4)
}

// status is the HTTP status of a failure code.
func (c code) status() int {
	switch c {
	case notFound:
		return http.StatusNotFound
	case rateLimited:
		return http.StatusTooManyRequests
	case serverError:
		return http.StatusInternalServerError
	case timeout:
		return http.StatusGatewayTimeout
	}
	return http.StatusBadRequest
}
