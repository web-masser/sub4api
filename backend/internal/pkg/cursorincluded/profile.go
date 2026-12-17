package cursorincluded

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
)

func toolProfileJSON(req cursorcloud.CreateAgentRequest) ([]byte, error) {
	return json.Marshal([]any{req.Model, customToolDefs(req.Tools), req.ToolChoice, req.DisableLocalTools, req.ToolKinds, req.CustomNames, req.NamespaceTools})
}

// legacyToolProfile reproduces the digest stored by older gateways.
func legacyToolProfile(req cursorcloud.CreateAgentRequest) ([32]byte, error) {
	config, err := toolProfileJSON(req)
	return sha256.Sum256(config), err
}

// Bind the callback to the effective SDK model and tool definitions. A client
// can change its selection policy for the next HTTP turn. parseClientTools
// already restricts named choices to one tool and toolRun.next enforces the
// current turn's required choice (including a fulfilled, repeated Chat
// choice on a live continuation). Never normalize away a disabled tool set.
func toolProfile(req cursorcloud.CreateAgentRequest) ([32]byte, error) {
	if req.Model != nil && UsesIncluded(req.Model.ID) {
		model := *req.Model
		model.Params = IncludedParams(model.ID)
		req.Model = &model
	}
	if req.ToolChoice == "auto" || req.ToolChoice == "required" ||
		(len(req.Tools) == 1 && req.ToolChoice == "call:"+req.Tools[0].Name) {
		req.ToolChoice = ""
	}
	if len(req.Tools) == 0 {
		return legacyToolProfile(req)
	}
	// The SDK definitions include RawMessage schemas. Explicit and default
	// schemas may have different key order, including in nested objects.
	config, err := toolProfileJSON(req)
	if err != nil {
		return [32]byte{}, err
	}
	decoder := json.NewDecoder(bytes.NewReader(config))
	decoder.UseNumber()
	var normalized any
	if err := decoder.Decode(&normalized); err != nil {
		return [32]byte{}, err
	}
	config, err = json.Marshal(normalized)
	return sha256.Sum256(config), err
}
