#!/usr/bin/env bash
# Runs the SDK tests against a freshly built httpbun, on a free port. Run from the repo root, or with `task llm-sdk-tests`.
set -o errexit -o nounset -o pipefail

mkdir -p bin
go build -o bin/httpbun-sdk-tests .

free_port() {
	python3 -c 'import socket; s = socket.socket(); s.bind(("localhost", 0)); print(s.getsockname()[1])'
}

port="$(free_port)"
bin/httpbun-sdk-tests --bind "localhost:$port" > /dev/null 2>&1 &
server_pid=$!
# A second server in fake LLM mode, with the fake's synthetic scripts (Polygone).
fake_port="$(free_port)"
bin/httpbun-sdk-tests --bind "localhost:$fake_port" --llm-scripts routes/llm/fake/testdata/scripts > /dev/null 2>&1 &
fake_pid=$!
trap 'kill "$server_pid" "$fake_pid"' EXIT

for p in "$port" "$fake_port"; do
	for _ in $(seq 50); do
		curl -fsS "http://localhost:$p/get" > /dev/null 2>&1 && break
		sleep 0.1
	done
done

cd llm-sdk-tests
BASE_URL="http://localhost:$port/llm" FAKE_BASE_URL="http://localhost:$fake_port/llm" uv run pytest -q tests
