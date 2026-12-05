package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

type modelTraceUpdateRepoStub struct {
	SettingRepository
	setCalls int
	value    string
}

func (r *modelTraceUpdateRepoStub) Set(_ context.Context, _, value string) error {
	r.setCalls++
	r.value = value
	return nil
}

func (r *modelTraceUpdateRepoStub) GetValue(context.Context, string) (string, error) {
	return r.value, nil
}

func TestModelTraceGPTReferenceParity(t *testing.T) {
	raw, err := os.ReadFile("testdata/modeltrace_gpt_reference.json")
	require.NoError(t, err)
	var samples []struct {
		Model         string `json:"model"`
		ExpectedCount int    `json:"expected_count"`
		ParsedCount   int    `json:"parsed_count"`
		Text          string `json:"text"`
	}
	require.NoError(t, json.Unmarshal(raw, &samples))
	require.Len(t, samples, 8)
	for _, sample := range samples {
		t.Run(sample.Model, func(t *testing.T) {
			prediction, commit, err := ModelTracePredictCommitted(sample.Text, sample.ExpectedCount)
			require.NoError(t, err)
			require.Equal(t, sample.Model, prediction.Model)
			require.Equal(t, sample.ParsedCount, prediction.ParsedCount)
			require.Greater(t, prediction.Probability, 0.97)
			require.Equal(t, modelTraceFallbackCommit, commit)
		})
	}
}

func TestModelTraceRejectsTruncatedChallenge(t *testing.T) {
	prediction, _, err := ModelTracePredictCommitted("1 2 3 4 5", 332)
	require.ErrorContains(t, err, "insufficient_numbers")
	require.Equal(t, 5, prediction.ParsedCount)
}

func TestModelTraceBankRejectsInvalidData(t *testing.T) {
	_, err := parseModelTraceBank([]byte(`{"schema":"robust-number-fingerprint-bank","models":[{"id":"gpt-1"}]}`))
	require.Error(t, err)
}

func TestRefreshModelTraceBankKeepsCurrentBankWhenSourceFails(t *testing.T) {
	previous := modelTraceActive.Load()
	t.Cleanup(func() { modelTraceActive.Store(previous) })

	fallback, err := modelTraceFallback()
	require.NoError(t, err)
	modelTraceActive.Store(&modelTraceVersion{bank: fallback, commit: modelTraceFallbackCommit})

	const latestCommit = "09a0ae5009d943aa6cb5dd3c914b83b7e70826ac"
	tests := []struct {
		name       string
		rawBody    string
		statusCode int
		wantErr    error
	}{
		{
			name:       "unsupported upstream schema",
			rawBody:    `{"schema":"unknown-future-bank","models":[]}`,
			statusCode: http.StatusOK,
			wantErr:    ErrModelTraceFingerprintSourceIncompatible,
		},
		{
			name:       "incomplete V6 must not replace the working bank",
			rawBody:    `{"schema":"absolute-dominance-v6-bank","models":[{"id":"a"},{"id":"b"}],"v6_portable":{"schema":"absolute_dominance_v6.portable.1","M":2,"present_sources":["a","b"]}}`,
			statusCode: http.StatusOK,
			wantErr:    ErrModelTraceFingerprintSourceIncompatible,
		},
		{
			name:       "source unavailable",
			statusCode: http.StatusServiceUnavailable,
			wantErr:    ErrModelTraceFingerprintSourceUnavailable,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			repo := &modelTraceUpdateRepoStub{}
			settings := NewSettingService(repo, nil)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/git/ref/heads/main":
					_, _ = fmt.Fprintf(w, `{"ref":"refs/heads/main","object":{"type":"commit","sha":%q}}`, latestCommit)
				case "/raw/" + latestCommit + "/data/unified_bank.json":
					w.WriteHeader(test.statusCode)
					_, _ = io.WriteString(w, test.rawBody)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			_, err := settings.refreshModelTraceBank(context.Background(), server.URL+"/git/ref/heads/main", server.URL+"/raw/", server.Client())
			require.ErrorIs(t, err, test.wantErr)
			require.Equal(t, modelTraceFallbackCommit, ModelTraceBankCommit())
			require.Zero(t, repo.setCalls)
		})
	}
}

func TestModelTraceSharedFingerprintRequiresAvailableGPTReference(t *testing.T) {
	for _, models := range [][]modelTraceModel{
		{{ID: "gpt-6-sol", Family: "gpt"}},
		{{ID: "gpt-6-astra", Family: "other"}},
	} {
		bank := &modelTraceBank{Models: models}
		require.Empty(t, bank.fingerprintModel("gpt-6.1-sol"))
		require.False(t, bank.fingerprintMatches("gpt-6.1-sol", "gpt-6-astra"))

		previous := modelTraceActive.Load()
		func() {
			defer modelTraceActive.Store(previous)
			modelTraceActive.Store(&modelTraceVersion{bank: bank, commit: "missing-reference-test"})
			models, err := ModelTraceTicketModels()
			require.NoError(t, err)
			require.NotContains(t, models, "gpt-6.1-sol")
		}()
	}
}
