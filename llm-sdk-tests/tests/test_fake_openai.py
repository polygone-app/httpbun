"""The fake LLM (Polygone, --llm-scripts) through the OpenAI SDK: a scripted tool loop as tool_calls."""

import json
import os

import openai
import pytest
from openai import OpenAI

TASK = {"x-polygone-task": "chat"}


@pytest.fixture
def client() -> OpenAI:
    base = os.getenv("FAKE_BASE_URL", "http://localhost:3091/llm")
    return OpenAI(base_url=base + "/v1", api_key="fake", max_retries=0, default_headers=TASK)


def test_scripted_tool_loop(client: OpenAI):
    messages = [{"role": "user", "content": "do it e2e:loop"}]
    tools = [{"type": "function", "function": {"name": "lookup", "parameters": {"type": "object"}}}]

    first = client.chat.completions.create(model="fake-echo", messages=messages, tools=tools)
    choice = first.choices[0]
    assert choice.finish_reason == "tool_calls"
    assert choice.message.content == "I will look it up."
    call = choice.message.tool_calls[0]
    assert call.id == "toolu_loop_1"
    assert call.function.name == "lookup"
    assert json.loads(call.function.arguments) == {"query": "widgets", "limit": 3}

    messages.append(choice.message.model_dump(exclude_none=True))
    messages.append({"role": "tool", "tool_call_id": call.id, "content": '{"count": 3}'})
    second = client.chat.completions.create(model="fake-echo", messages=messages, tools=tools)
    assert second.choices[0].finish_reason == "stop"
    assert second.choices[0].message.content == "Found three widgets."
    assert second.choices[0].message.tool_calls is None


def test_scripted_stream_matches_answer(client: OpenAI):
    messages = [{"role": "user", "content": "do it e2e:loop"}]
    answer = client.chat.completions.create(model="fake-echo", messages=messages)

    content, arguments, finish, usage = "", "", None, None
    for chunk in client.chat.completions.create(
        model="fake-echo", messages=messages, stream=True, stream_options={"include_usage": True}
    ):
        if chunk.usage is not None:
            usage = chunk.usage
        for choice in chunk.choices:
            content += choice.delta.content or ""
            for call in choice.delta.tool_calls or []:
                arguments += call.function.arguments or ""
            finish = choice.finish_reason or finish

    assert content == answer.choices[0].message.content
    assert json.loads(arguments) == json.loads(
        answer.choices[0].message.tool_calls[0].function.arguments
    )
    assert finish == "tool_calls"
    assert usage is not None
    assert usage.prompt_tokens == answer.usage.prompt_tokens
    assert usage.completion_tokens == answer.usage.completion_tokens


def test_stream_has_no_usage_chunk_without_include_usage(client: OpenAI):
    chunks = list(
        client.chat.completions.create(
            model="fake-echo", messages=[{"role": "user", "content": "e2e:loop"}], stream=True
        )
    )
    assert all(chunk.usage is None for chunk in chunks)


def test_failure_models(client: OpenAI):
    with pytest.raises(openai.RateLimitError) as rate_limited:
        client.chat.completions.create(
            model="fake-429", messages=[{"role": "user", "content": "hi"}]
        )
    assert rate_limited.value.response.headers["retry-after"] == "1"
    with pytest.raises(openai.InternalServerError):
        client.chat.completions.create(
            model="fake-5xx", messages=[{"role": "user", "content": "hi"}]
        )
    with pytest.raises(openai.BadRequestError):
        client.chat.completions.create(
            model="fake-400", messages=[{"role": "user", "content": "hi"}]
        )
