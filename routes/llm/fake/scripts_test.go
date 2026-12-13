package fake

import (
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadRefusesInvalidScripts(t *testing.T) {
	cases := map[string]struct {
		file, content, wants string
	}{
		"invalid YAML":  {"chat.yaml", "loop: [", "chat.yaml"},
		"no turns":      {"chat.yaml", "loop:\n  turns: []\n", `script "loop" has no turns`},
		"bad delay":     {"chat.yaml", "loop:\n  turns:\n    - delay: soon\n", `script "loop" turn 0: delay`},
		"bad task name": {"Chat.yaml", "loop:\n  turns:\n    - content: []\n", "Chat.yaml"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Load(fstest.MapFS{tc.file: {Data: []byte(tc.content)}})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wants)
		})
	}
}

func TestLoadSkipsConfigMapDirectories(t *testing.T) {
	tasks, err := Load(fstest.MapFS{
		"chat.yaml":               {Data: []byte("loop:\n  turns:\n    - content: []\n")},
		"..data/chat.yaml":        {Data: []byte("not: [valid")},
		"..2026_12_13/smoke.yaml": {Data: []byte("not: [valid")},
		"README.md":               {Data: []byte("not a script")},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"chat"}, keys(tasks))
}

func TestLoadDirRefusesMissingOrEmpty(t *testing.T) {
	_, err := LoadDir(t.TempDir() + "/missing")
	assert.Error(t, err)
	_, err = LoadDir(t.TempDir())
	assert.ErrorContains(t, err, "no *.yaml")
	tasks, err := LoadDir("testdata/scripts")
	require.NoError(t, err)
	assert.Contains(t, tasks["chat"], "loop")
}

func keys(tasks map[string]map[string]Script) []string {
	var out []string
	for task := range tasks {
		out = append(out, task)
	}
	return out
}
