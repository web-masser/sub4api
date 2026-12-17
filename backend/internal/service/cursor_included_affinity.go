package service

import (
	"context"
	"errors"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorincluded"
)

func (s *OpenAIGatewayService) cursorRoundStore() cursorincluded.RoundStore {
	store, _ := s.cache.(cursorincluded.RoundStore)
	return store
}

func (s *OpenAIGatewayService) CursorContinuationForKey(ctx context.Context, key *APIKey, ids []string) (int64, bool, error) {
	if key == nil {
		return 0, false, cursorincluded.ErrGatewayKeyChanged
	}
	return s.cursorContinuationAccount(ctx, key.ID, key.UserID, ids)
}

// CursorContinuationAccountID only reads the reservation: a rejected request,
// a full account or a busy upstream key must leave the callback retryable.
func (s *OpenAIGatewayService) CursorContinuationAccountID(ctx context.Context, callerKeyID int64, ids []string) (int64, bool, error) {
	return s.cursorContinuationAccount(ctx, callerKeyID, 0, ids)
}

func (s *OpenAIGatewayService) cursorContinuationAccount(ctx context.Context, callerKeyID, userID int64, ids []string) (int64, bool, error) {
	cp, err := cursorincluded.LookupCheckpointForCaller(ctx, s.cursorRoundStore(), callerKeyID, userID, ids)
	if errors.Is(err, cursorincluded.ErrRoundClaimed) {
		// A local receipt is only an affinity hint. Normal account eligibility
		// still applies, and forwarding verifies the complete request again.
		key := cursorReplyKeyFor(callerKeyID, ids)
		if id := s.cursorReplies.account(key); id > 0 {
			return id, true, nil
		}
		if shared, ok := s.cache.(cursorReplyStore); ok && callerKeyID > 0 {
			value, loadErr := shared.LoadCursorReply(ctx, key.sharedID())
			if loadErr != nil {
				return 0, false, cursorincluded.ErrRoundStore
			}
			if id := cursorSharedAccount(value); id > 0 {
				return id, true, nil
			}
		}
	}
	if errors.Is(err, cursorincluded.ErrRoundMissing) {
		// No trusted owner: route like a fresh request. The forwarding
		// path validates a complete history before using any capacity.
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if cp != nil {
		return cp.AccountID(), cp.AccountID() > 0, nil
	}
	return cursorincluded.ContinuationAccountID(callerKeyID, ids)
}

type openAICursorIncludedContinuationAccountKey struct{}

// WithOpenAICursorIncludedContinuationAccount pins a live or restored reply
// to the Cursor account that issued the call. The account is still
// selected by the ordinary scheduler, which retains capacity and eligibility
// checks.
func WithOpenAICursorIncludedContinuationAccount(ctx context.Context, accountID int64) context.Context {
	if accountID <= 0 {
		return ctx
	}
	return context.WithValue(ctx, openAICursorIncludedContinuationAccountKey{}, accountID)
}
