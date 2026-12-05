package service

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestModelTraceV6RejectsInvalidBanks(t *testing.T) {
	models := []modelTraceModel{{ID: "a"}, {ID: "b"}}
	for _, tc := range []struct {
		schema  string
		count   int
		sources []string
		models  []modelTraceModel
		want    string
	}{
		{"future", 2, []string{"a", "b"}, models, "schema"},
		{modelTraceV6PortableSchema, 3, []string{"a", "b"}, models, "count"},
		{modelTraceV6PortableSchema, 2, []string{"b", "a"}, models, "order"},
		{modelTraceV6PortableSchema, 2, []string{"a", "a"}, []modelTraceModel{{ID: "a"}, {ID: "a"}}, "order"},
		{modelTraceV6PortableSchema, 2, []string{"a", "b"}, models, "blocks"},
	} {
		raw, err := json.Marshal(map[string]any{
			"schema": modelTraceV6BankSchema, "models": tc.models,
			"v6_portable": map[string]any{"schema": tc.schema, "M": tc.count, "present_sources": tc.sources},
		})
		require.NoError(t, err)
		_, err = parseModelTraceBank(raw)
		require.ErrorContains(t, err, tc.want)
	}
}

func TestModelTraceV6BundledCore(t *testing.T) {
	r, err := gzip.NewReader(bytes.NewReader(modelTraceV6Core))
	require.NoError(t, err)
	core, err := io.ReadAll(r)
	require.NoError(t, err)
	require.NoError(t, r.Close())
	require.Equal(t, "41d2db86d6a9cf6b1e8a4b6e57bf334279babcd2cecfd9c4800fe3e7a8bf72f8", fmt.Sprintf("%x", sha256.Sum256(core)))
	program, err := modelTraceV6Program()
	require.NoError(t, err)
	require.NotNil(t, program)
}

func TestModelTraceV6PackedTensorLengths(t *testing.T) {
	require.True(t, modelTraceV6PackedSize("AAAAAA==", 4))
	require.False(t, modelTraceV6PackedSize("AAAAAA==", 5), "padding must match the real byte count")
	require.False(t, modelTraceV6PackedSize("////////", 4))
	require.False(t, modelTraceV6PackedSize("!!!!", 3))
}

// Offline parity and upgrade test. Point MODELTRACE_V6_REFERENCE_BANK at
// data/unified_bank.json from this revision. No test contacts GitHub.
func TestModelTraceV6ReferenceUpdateAndReload(t *testing.T) {
	const commit = "09a0ae5009d943aa6cb5dd3c914b83b7e70826ac"
	path := os.Getenv("MODELTRACE_V6_REFERENCE_BANK")
	if path == "" {
		t.Skip("set MODELTRACE_V6_REFERENCE_BANK to run the upstream parity test")
	}
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "77e3a4b469ffdd8de4a546cc790cf71b72caf6e3de777ccb82e2ce9d39b697f7", fmt.Sprintf("%x", sha256.Sum256(raw)))
	prev := modelTraceActive.Swap(nil)
	t.Cleanup(func() { modelTraceActive.Store(prev) })
	inFlight, err := NewModelTraceDiagnosticChallenge()
	require.NoError(t, err)
	repo := &modelTraceUpdateRepoStub{}
	settings := NewSettingService(repo, nil)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/main":
			_, _ = fmt.Fprintf(w, `{"ref":"refs/heads/main","object":{"type":"commit","sha":%q}}`, commit)
		case "/" + commit + "/data/unified_bank.json":
			_, _ = w.Write(raw)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	got, err := settings.refreshModelTraceBank(context.Background(), server.URL+"/main", server.URL+"/", server.Client())
	require.NoError(t, err)
	require.Equal(t, commit, got)
	require.Equal(t, 1, repo.setCalls)
	require.Len(t, modelTraceActive.Load().bank.Models, 22)
	require.Equal(t, modelTraceFallbackCommit, EvaluateCodexDiagnostic("gpt-5.4", "", inFlight).FingerprintCommit,
		"a diagnostic started before the update must keep its original scoring bank")
	var saved map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(repo.value), &saved))
	require.Len(t, saved, 2, "the persistent format remains commit + bank data, never executable code")
	require.Contains(t, saved, "data")
	require.Contains(t, saved, "commit")
	got, err = settings.refreshModelTraceBank(context.Background(), server.URL+"/main", server.URL+"/", server.Client())
	require.NoError(t, err)
	require.Equal(t, commit, got)
	require.Equal(t, 1, repo.setCalls, "checking an unchanged revision must not rewrite the bank")
	server.Close()
	modelTraceActive.Store(nil)
	require.NoError(t, settings.LoadModelTraceBank(context.Background()))
	require.Equal(t, commit, ModelTraceBankCommit())
	challenge, err := NewModelTraceDiagnosticChallenge()
	require.NoError(t, err)
	require.GreaterOrEqual(t, challenge.ExpectedCount, 308)
	require.LessOrEqual(t, challenge.ExpectedCount, 342)

	sequence := make([]string, 100)
	for i := range sequence {
		sequence[i] = strconv.Itoa(i + 1)
	}
	verdict := EvaluateCodexDiagnostic("gpt-6.2-sol", strings.Join(sequence, " "), ModelTraceChallenge{ExpectedCount: 100})
	require.Equal(t, "uncertain", verdict.Status)
	require.Equal(t, commit, verdict.FingerprintCommit)
	require.Equal(t, "claude-opus-4-8", verdict.PredictedModel)
	require.Equal(t, 100, verdict.ParsedCount)
	require.Equal(t, "outside_library_or_incompatible", verdict.Reason)
	require.InDelta(t, 0.01833756502796773, verdict.Probability, 1e-8)

	// Golden absolute probabilities from upstream analyzeGlobalOutputs with
	// exactly one answer and its default operating point. In particular a
	// matching top candidate at p=0.56 is NOT an accepted attribution.
	for _, tc := range []struct {
		model, status, reason string
		p                     float64
	}{
		{"gpt-5.4", "normal", "", 0.9988551938517478},
		{"gpt-6-astra", "uncertain", "insufficient_margin_over_rival", 0.560299953639735},
		{"gpt-6.2-astra", "normal", "", 0.9548776733019416},
	} {
		text, expected := referenceSampleText(t, tc.model)
		v := EvaluateCodexDiagnostic(tc.model, text, ModelTraceChallenge{ExpectedCount: expected})
		require.Equal(t, commit, v.FingerprintCommit)
		require.Equal(t, tc.model, v.PredictedModel)
		require.Equal(t, tc.status, v.Status)
		require.Equal(t, tc.reason, v.Reason)
		require.InDelta(t, tc.p, v.Probability, 1e-8)
	}
	text, expected := referenceSampleText(t, "gpt-6.2-astra")
	mismatch := EvaluateCodexDiagnostic("gpt-6.2-sol", text, ModelTraceChallenge{ExpectedCount: expected})
	require.Equal(t, "degraded", mismatch.Status, "accepted independent V6 classes must not use the legacy 6.2 group fallback")
	require.Equal(t, "fingerprint_mismatch", mismatch.Reason)
}
