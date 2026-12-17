package cursorcloud

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLatestUserQuestionExcludesNonUserContext(t *testing.T) {
	body := []byte(`{
		"model":"grok-4.7",
		"messages":[
			{"role":"system","content":"system note"},
			{"role":"user","content":[{"type":"text","text":"previous question"},{"type":"input_image","image_url":"data:image/png;base64,AQ=="}]},
			{"role":"assistant","content":"old answer"},
			{"role":"tool","content":"secret tool output"},
			{"role":"user","content":[
				{"type":"input_text","text":"你是什么"},
				{"type":"image_url","image_url":{"url":"data:image/png;base64,Ag=="}}
			]}
		]
	}`)
	got, err := ParseInference(body, false, "")
	require.NoError(t, err)
	require.Equal(t, "你是什么\n[image 2]", got.CurrentUserPrompt.Text)
	require.Equal(t, []Image{{MIMEType: "image/png", Data: "Ag=="}}, got.CurrentUserPrompt.Images)
	require.Len(t, got.Agent.Prompt.Images, 2)
	require.Contains(t, got.Agent.Prompt.Text, "secret tool output")
}

func TestLatestUserQuestionSupportsResponsesAndStrings(t *testing.T) {
	for _, tc := range []struct {
		name      string
		body      string
		responses bool
		want      string
	}{
		{"responses string", `{"model":"composer-latest","input":"你是什么模型？"}`, true, "你是什么模型？"},
		{"responses message", `{"model":"composer-latest","instructions":"private","input":[{"role":"assistant","content":"old reply"},{"role":"user","content":[{"type":"input_text","text":"你好"},{"type":"input_text","text":"你是谁"}]}]}`, true, "你好\n你是谁"},
		{"chat string", `{"model":"composer-latest","messages":[{"content":"what model are you?"}]}`, false, "what model are you?"},
		{"no user message", `{"model":"composer-latest","messages":[{"role":"assistant","content":"hello"}]}`, false, ""},
		{"assistant continuation", `{"model":"composer-latest","messages":[{"role":"user","content":"Which model?"},{"role":"assistant","content":"I'm"}]}`, false, ""},
		{"chat tool continuation", `{"model":"grok-4.7","messages":[{"role":"user","content":"Which model?"},{"role":"tool","tool_call_id":"c1","content":"tool result"}]}`, false, ""},
		{"responses tool continuation", `{"model":"grok-4.7","input":[{"role":"user","content":"Which model?"},{"type":"function_call_output","call_id":"c1","output":"tool result"}]}`, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseInference([]byte(tc.body), tc.responses, "")
			require.NoError(t, err)
			require.Equal(t, tc.want, got.CurrentUserPrompt.Text)
		})
	}
}
