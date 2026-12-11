// Package cursorcloud translates between the Cursor Cloud Agents API and the
// gateway's inference protocols. Cursor model IDs are discovered, not guessed.
package cursorcloud

import (
	"context"
	"slices"

	"github.com/MACOS-DO/sub4api/internal/pkg/openai"
)

const BaseURL = "https://api.cursor.com"

type ModelList struct {
	Items []struct {
		ID      string   `json:"id"`
		Aliases []string `json:"aliases"`
	} `json:"items"`
}

// DefaultSelection resolves the gateway alias before the one billable POST.
// Some accounts list "default" and reject a create without model. For catalogs
// without that selector, retain the documented omission rather than guessing an ID.
func (c *Client) DefaultSelection(ctx context.Context) (*ModelSelection, error) {
	list, err := c.Models(ctx)
	if err != nil {
		return nil, err
	}
	const selector = "default"
	for _, m := range list.Items {
		if m.ID == selector || (m.ID != "" && slices.Contains(m.Aliases, selector)) {
			return &ModelSelection{ID: selector}, nil
		}
	}
	return nil, nil
}

// PublicModels projects only the operator-selected IDs, never private mapping targets.
func PublicModels(ids []string) []openai.Model {
	models := make([]openai.Model, 0, len(ids))
	for _, id := range ids {
		models = append(models, openai.Model{ID: id, Object: "model", OwnedBy: "cursor", Type: "model", DisplayName: id})
	}
	return models
}
