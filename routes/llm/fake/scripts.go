// Package fake is Polygone's fake LLM, ported from the platform's in-process fake (ai-gateway-api ADR 0001, infra
// ADR 0105 D7). It is on only when --llm-scripts is set; without it, upstream's /llm mocks answer as before.
//
// The model id picks the behaviour (fake-echo, fake-tool, fake-think, fake-headers, fake-script, and the failure
// models fake-429, fake-5xx, fake-timeout, fake-400, fake-slow). A request whose user text or tool results carry an
// `e2e:<name>` marker, or else hold a script's `inputs_contain`, is answered from the `x-polygone-task` header's
// `<task>.yaml` instead, whatever the model, so an e2e test scripts a whole tool loop.
package fake

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"regexp"
	"strings"
	"time"

	yaml "go.yaml.in/yaml/v4"
)

// Script is the scripted turns of one e2e conversation. Turn i answers the request carrying i assistant messages, so a
// tool loop replays in order; a request past the last turn gets the last one.
type Script struct {
	Turns []Turn `yaml:"turns"`
	// InputsContain picks the script, when no marker does, for a request whose user text holds it. A completion's
	// prefix cannot carry a marker and still compile.
	InputsContain string `yaml:"inputs_contain"`
}

type Turn struct {
	StopReason string `yaml:"stop_reason"`
	// Delay is a Go duration waited before the answer, so a script can make a whole chat slow.
	Delay   string  `yaml:"delay"`
	Content []Block `yaml:"content"`
	// Usage overrides the computed token counts, for billing's checks of cache tokens.
	Usage *Usage `yaml:"usage"`
}

func (t Turn) delay() (time.Duration, error) {
	if t.Delay == "" {
		return 0, nil
	}
	return time.ParseDuration(t.Delay)
}

// Usage is a turn's token counts, as a script writes them.
type Usage struct {
	Input         int `yaml:"input"`
	Output        int `yaml:"output"`
	CacheRead     int `yaml:"cache_read"`
	CacheCreation int `yaml:"cache_creation"`
}

// Block is one content block, in a script, a request or an answer: text, tool_use, tool_result, or the model's
// reasoning (thinking, redacted_thinking), which a tool loop echoes back unchanged.
type Block struct {
	Type      string          `yaml:"type" json:"type"`
	Text      string          `yaml:"text" json:"text,omitempty"`
	ID        string          `yaml:"id" json:"id,omitempty"`
	Name      string          `yaml:"name" json:"name,omitempty"`
	Input     any             `yaml:"input" json:"-"`
	InputJSON json.RawMessage `yaml:"-" json:"input,omitempty"`
	ToolUseID string          `yaml:"-" json:"tool_use_id,omitempty"`
	Content   string          `yaml:"-" json:"content,omitempty"`
	Thinking  string          `yaml:"thinking" json:"thinking,omitempty"`
	Signature string          `yaml:"signature" json:"signature,omitempty"`
	Data      string          `yaml:"data" json:"data,omitempty"`
}

// taskName is what an `x-polygone-task` value and a scripts file name must look like, as an e2e marker's name.
var taskName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// LoadDir reads the scripts of a directory, which must exist and hold at least one `<task>.yaml`.
func LoadDir(dir string) (map[string]map[string]Script, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return nil, fmt.Errorf("fake: scripts: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("fake: scripts: %s is not a directory", dir)
	}
	tasks, err := Load(os.DirFS(dir))
	if err != nil {
		return nil, err
	}
	if len(tasks) == 0 {
		return nil, fmt.Errorf("fake: scripts: no *.yaml in %s", dir)
	}
	return tasks, nil
}

// Load reads every `<task>.yaml` at the root of fsys, which skips a mounted ConfigMap's `..data` directory. An invalid
// script fails the boot, not a test.
func Load(fsys fs.FS) (map[string]map[string]Script, error) {
	files, err := fs.Glob(fsys, "*.yaml")
	if err != nil {
		return nil, err
	}
	tasks := map[string]map[string]Script{}
	for _, file := range files {
		task := strings.TrimSuffix(path.Base(file), ".yaml")
		if !taskName.MatchString(task) {
			return nil, fmt.Errorf("fake: %s: the task name must match %s", file, taskName)
		}
		raw, err := fs.ReadFile(fsys, file)
		if err != nil {
			return nil, err
		}
		var byName map[string]Script
		if err := yaml.Unmarshal(raw, &byName); err != nil {
			return nil, fmt.Errorf("fake: %s: %w", file, err)
		}
		for name, script := range byName {
			if len(script.Turns) == 0 {
				return nil, fmt.Errorf("fake: %s: script %q has no turns", file, name)
			}
			for index, turn := range script.Turns {
				if _, err := turn.delay(); err != nil {
					return nil, fmt.Errorf("fake: %s: script %q turn %d: delay: %w", file, name, index, err)
				}
			}
		}
		tasks[task] = byName
	}
	return tasks, nil
}
