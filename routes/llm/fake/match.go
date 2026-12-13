package fake

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// marker is how a test names its script, in any user text or tool result.
var marker = regexp.MustCompile(`e2e:([a-z0-9][a-z0-9-]{0,62})`)

// userTexts calls fn on each text a user turn carries, tool results included, in order, until fn returns true.
func userTexts(req Request, fn func(string) bool) bool {
	for _, message := range req.Messages {
		if message.Role != "user" {
			continue
		}
		for _, block := range message.Content {
			if fn(block.Text) || fn(block.Content) {
				return true
			}
		}
	}
	return false
}

// markerName is the first e2e marker in the user turns.
func markerName(req Request) (string, bool) {
	var name string
	found := userTexts(req, func(text string) bool {
		if match := marker.FindStringSubmatch(text); match != nil {
			name = match[1]
			return true
		}
		return false
	})
	return name, found
}

// matchingScript is the first script of byName, by name, whose inputs_contain is in a user text.
func matchingScript(byName map[string]Script, req Request) (string, bool) {
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		want := byName[name].InputsContain
		if want == "" {
			continue
		}
		if userTexts(req, func(text string) bool { return strings.Contains(text, want) }) {
			return name, true
		}
	}
	return "", false
}

func assistantTurns(req Request) int {
	count := 0
	for _, message := range req.Messages {
		if message.Role == "assistant" {
			count++
		}
	}
	return count
}

// toolResults maps each tool_use id to its result's content, from the user turns.
func toolResults(req Request) map[string]string {
	results := map[string]string{}
	for _, message := range req.Messages {
		if message.Role != "user" {
			continue
		}
		for _, block := range message.Content {
			if block.Type == "tool_result" {
				results[block.ToolUseID] = block.Content
			}
		}
	}
	return results
}

// reference is a script's pointer into an earlier tool result: a string input value that is exactly
// "{{result:<tool_use_id>.<path>}}" becomes the value at that dotted path in that result's JSON, so a chat script can
// use the ids the platform made.
var reference = regexp.MustCompile(`^\{\{result:([A-Za-z0-9_-]+)\.([A-Za-z0-9_.]+)\}\}$`)

// resolve replaces every reference in a scripted input. A reference to a result that is absent, not JSON or lacks the
// path is an error. Numbers keep their digits (UseNumber).
func resolve(value any, results map[string]string) (any, error) {
	switch typed := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			resolved, err := resolve(item, results)
			if err != nil {
				return nil, err
			}
			out[key] = resolved
		}
		return out, nil
	case []any:
		out := make([]any, len(typed))
		for index, item := range typed {
			resolved, err := resolve(item, results)
			if err != nil {
				return nil, err
			}
			out[index] = resolved
		}
		return out, nil
	case string:
		match := reference.FindStringSubmatch(typed)
		if match == nil {
			return typed, nil
		}
		content, ok := results[match[1]]
		if !ok {
			return nil, fmt.Errorf("no tool result for %s", match[1])
		}
		decoder := json.NewDecoder(strings.NewReader(content))
		decoder.UseNumber()
		var found any
		if err := decoder.Decode(&found); err != nil {
			return nil, fmt.Errorf("tool result %s is not JSON", match[1])
		}
		for _, key := range strings.Split(match[2], ".") {
			object, ok := found.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("tool result %s has no %s", match[1], match[2])
			}
			if found, ok = object[key]; !ok {
				return nil, fmt.Errorf("tool result %s has no %s", match[1], match[2])
			}
		}
		return found, nil
	}
	return value, nil
}
