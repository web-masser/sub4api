package reauthorize

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPhonePoolStateJSONNormalizesEmptyCollections(t *testing.T) {
	payload, err := json.Marshal(PhonePoolState{})
	require.NoError(t, err)

	var decoded map[string]any
	require.NoError(t, json.Unmarshal(payload, &decoded))
	assert.Equal(t, []any{}, decoded["entries"])
	assert.Equal(t, map[string]any{}, decoded["used"])
	assert.Equal(t, map[string]any{}, decoded["banned"])
	assert.Equal(t, map[string]any{}, decoded["last_used"])
	assert.Equal(t, map[string]any{}, decoded["purchased_at"])
}

func TestPhonePoolStateJSONNormalizesLegacyNullCollections(t *testing.T) {
	var state PhonePoolState
	err := json.Unmarshal([]byte(`{
		"entries": null,
		"used": null,
		"banned": null,
		"last_used": null,
		"purchased_at": null
	}`), &state)
	require.NoError(t, err)

	assert.NotNil(t, state.Entries)
	assert.NotNil(t, state.Used)
	assert.NotNil(t, state.Banned)
	assert.NotNil(t, state.LastUsed)
	assert.NotNil(t, state.PurchasedAt)
}

func TestPhonePoolClearAllRemovesEntriesAndMetadata(t *testing.T) {
	path := filepath.Join(t.TempDir(), "phones.json")
	initial := PhonePoolState{
		Entries: []PhoneEntry{{Phone: "15550000001"}, {Phone: "15550000002"}},
		Used:    map[string]int{"15550000001": 2},
		Banned: map[string]BannedPhone{
			"15550000002": {Reason: "test", BannedAt: time.Now().Format(time.RFC3339)},
		},
		LastUsed:    map[string]time.Time{"15550000001": time.Now()},
		PurchasedAt: map[string]time.Time{"15550000002": time.Now()},
		SourcesText: "15550000001----https://sms.example/1",
	}
	raw, err := json.Marshal(initial)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, raw, 0o644))

	p := &PhonePool{st: &store[PhonePoolState]{path: path}}
	cleared, err := p.ClearAll()
	require.NoError(t, err)
	assert.Equal(t, 2, cleared)

	state := p.Snapshot()
	assert.Empty(t, state.Entries)
	assert.Empty(t, state.Used)
	assert.Empty(t, state.Banned)
	assert.Empty(t, state.LastUsed)
	assert.Empty(t, state.PurchasedAt)
	assert.Empty(t, state.SourcesText)
}

func TestToE164Phone(t *testing.T) {
	assert.Equal(t, "+16399511714", toE164Phone("16399511714"))
	assert.Equal(t, "+16399511714", toE164Phone("+16399511714"))
	assert.Equal(t, "+16399511714", toE164Phone(" +1 639-951-1714 "))
	assert.Equal(t, "+16399511714", toE164Phone("0016399511714"))
	assert.Equal(t, "", toE164Phone("   "))
}

func TestClassifyPhoneErrorInvalidNumber(t *testing.T) {
	errText := `400: { "error": { "message": "Invalid phone number. Please try again.", "code": "invalid_phone_number" } }`
	assert.Equal(t, "invalid_phone_number", classifyPhoneError(errText))
}

func TestExtractSMSCodeFromSmsapisYesLine(t *testing.T) {
	code := ExtractSMSCode("yes|您的验证代码是: 949254|(OpenAI+Chatgpt)", 0)
	assert.Equal(t, "949254", code)
}

func TestAllocatePersistsUsageOntoSnapshotEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "phones.json")
	p := &PhonePool{
		st:  &store[PhonePoolState]{path: path},
		cfg: Config{PhonePoolMaxUsage: 1, PhoneCooldownSec: 0},
	}
	n, err := p.ImportText("18738975831----http://sms.example/1\n14504230009----http://sms.example/2")
	require.NoError(t, err)
	assert.Equal(t, 2, n)

	entry, err := p.Allocate(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "18738975831", entry.Phone)
	assert.Equal(t, 1, entry.Used)

	state := p.Snapshot()
	require.Len(t, state.Entries, 2)
	assert.Equal(t, 1, state.Entries[0].Used)
	assert.Equal(t, 0, state.Entries[1].Used)
	assert.Equal(t, 1, state.Used["18738975831"])
	assert.Contains(t, state.LastUsed, "18738975831")
}
