// Package cursorcloud translates between the Cursor Cloud Agents API and the
// gateway's inference protocols. Cursor model IDs are discovered, not guessed.
package cursorcloud

const BaseURL = "https://api.cursor.com"

type ModelList struct {
	Items []struct {
		ID      string   `json:"id"`
		Aliases []string `json:"aliases"`
	} `json:"items"`
}
