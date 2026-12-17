package cursorincluded

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"testing"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
	"github.com/stretchr/testify/require"
)

func parseProfileRequest(t *testing.T, fields string) cursorcloud.CreateAgentRequest {
	t.Helper()
	input, err := cursorcloud.ParseInference([]byte(`{"model":"grok-4.6","input":"question",`+fields+`}`), true, "")
	require.NoError(t, err)
	return input.Agent
}

func profileDigest(t *testing.T, req cursorcloud.CreateAgentRequest) [32]byte {
	t.Helper()
	digest, err := toolProfile(req)
	require.NoError(t, err)
	return digest
}

func TestToolProfileEquivalentResponsesSettings(t *testing.T) {
	const tools = `"tools":[{"type":"function","name":"lookup"}]`
	base := parseProfileRequest(t, tools)
	want := profileDigest(t, base)
	for name, fields := range map[string]string{
		"auto":                  tools + `,"tool_choice":"auto"`,
		"required":              tools + `,"tool_choice":"required"`,
		"named selection":       `"tools":[{"type":"function","name":"lookup"},{"type":"function","name":"other"}],"tool_choice":{"type":"function","name":"lookup"}`,
		"explicit schema":       `"tools":[{"type":"function","name":"lookup","parameters":{"properties":{},"type":"object"}}]`,
		"overridden parameters": tools + `,"cursor":{"model_params":[{"id":"fast","value":"true"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			req := parseProfileRequest(t, fields)
			before := *req.Model
			before.Params = append([]cursorcloud.ModelParam(nil), before.Params...)
			require.Equal(t, want, profileDigest(t, req))
			require.Equal(t, before, *req.Model)
			legacy, err := legacyToolProfile(req)
			require.NoError(t, err)
			original, err := json.Marshal([]any{req.Model, customToolDefs(req.Tools), req.ToolChoice, req.DisableLocalTools, req.ToolKinds, req.CustomNames, req.NamespaceTools})
			require.NoError(t, err)
			require.Equal(t, sha256.Sum256(original), legacy)
		})
	}
}

func TestToolProfilePreservesToolAndModelChanges(t *testing.T) {
	req := parseProfileRequest(t, `"tools":[{"type":"function","name":"lookup"}]`)
	want := profileDigest(t, req)
	for name, fields := range map[string]string{
		"none":                  `"tools":[{"type":"function","name":"lookup"}],"tool_choice":"none"`,
		"description":           `"tools":[{"type":"function","name":"lookup","description":"changed"}]`,
		"additional tool":       `"tools":[{"type":"function","name":"lookup"},{"type":"function","name":"other"}]`,
		"other named selection": `"tools":[{"type":"function","name":"lookup"},{"type":"function","name":"other"}],"tool_choice":{"type":"function","name":"other"}`,
		"custom tool":           `"tools":[{"type":"custom","name":"lookup","parameters":{"type":"object","properties":{}}}]`,
	} {
		t.Run(name, func(t *testing.T) {
			require.NotEqual(t, want, profileDigest(t, parseProfileRequest(t, fields)))
		})
	}
	req.ToolChoice = "none"
	require.NotEqual(t, want, profileDigest(t, req))
	req.ToolChoice = ""
	req.Model.ID = "grok-4.7"
	require.NotEqual(t, want, profileDigest(t, req))
	req.Model.ID = "external"
	external := profileDigest(t, req)
	req.Model.Params = []cursorcloud.ModelParam{{ID: "fast", Value: "true"}}
	require.NotEqual(t, external, profileDigest(t, req))
}

func TestToolProfileSchemaOrderAndPrecision(t *testing.T) {
	req := parseProfileRequest(t, `"tools":[{"type":"function","name":"lookup","parameters":{"properties":{"id":{"type":"integer","maximum":9007199254740993}},"type":"object"}}]`)
	want := profileDigest(t, req)
	req.Tools[0].Parameters = json.RawMessage(`{"type":"object","properties":{"id":{"type":"integer","maximum":9007199254740993}}}`)
	require.Equal(t, want, profileDigest(t, req))
	req.Tools[0].Parameters = json.RawMessage(`{"type":"object","properties":{"id":{"type":"integer","maximum":9007199254740992}}}`)
	require.NotEqual(t, want, profileDigest(t, req))
	req.Tools[0].Parameters = json.RawMessage(`{"type":`)
	_, err := toolProfile(req)
	require.Error(t, err)
}

func TestToolProfileRequiredChoiceStillAppliesToCurrentTurn(t *testing.T) {
	for _, choice := range []string{`"auto"`, `"required"`, `{"type":"function","name":"lookup"}`} {
		req := parseProfileRequest(t, `"tools":[{"type":"function","name":"lookup"}],"tool_choice":`+choice)
		ctx, cancel := context.WithCancel(t.Context())
		run := &toolRun{ctx: ctx, cancel: cancel, events: make(chan turnEvent, 1), profile: profileDigest(t, req)}
		run.events <- turnEvent{end: &turnResult{}}
		_, _, err := run.next(ctx, req, nil, nil)
		cancel()
		if choice == `"auto"` {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, "required tool_choice")
		}
	}
}
