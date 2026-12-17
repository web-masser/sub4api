package repository

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorincluded"
	"github.com/redis/go-redis/v9"
)

var _ cursorincluded.RoundStore = (*gatewayCache)(nil)

const cursorRoundPrefix = "cursor:included:round:v1:"

// A receipt is not a live callback. Retain it from the time of acceptance,
// independent of how little of the original reply window remained.
const cursorRoundClaimed = "claimed"
const cursorReceiptTTL = 24 * time.Hour

func cursorReceipt(value string) string {
	return fmt.Sprintf("%s:%x", cursorRoundClaimed, sha256.Sum256([]byte(value)))
}

var claimCursorRoundScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) ~= ARGV[1] then return 0 end
redis.call("SET", KEYS[1], ARGV[2], "PX", ARGV[3])
return 1
`)

func (c *gatewayCache) SaveCursorRound(ctx context.Context, id, value string, ttl time.Duration) error {
	ok, err := c.rdb.SetNX(ctx, cursorRoundPrefix+id, value, ttl).Result()
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("Cursor tool batch already exists")
	}
	return nil
}

func (c *gatewayCache) LoadCursorRound(ctx context.Context, id string) (string, error) {
	value, err := c.rdb.Get(ctx, cursorRoundPrefix+id).Result()
	if err == nil && (value == cursorRoundClaimed || strings.HasPrefix(value, cursorRoundClaimed+":")) {
		return "", cursorincluded.ErrRoundClaimed
	}
	if errors.Is(err, redis.Nil) {
		return "", nil
	}
	return value, err
}

func (c *gatewayCache) ClaimCursorRound(ctx context.Context, id, expected, owner string) (bool, error) {
	if owner == "" || expected == cursorRoundClaimed || strings.HasPrefix(expected, cursorRoundClaimed+":") {
		return false, nil
	}
	// Even a detached claim must have a unique owner. Never transition a
	// legacy bare "claimed" receipt, which has no proof of ownership.
	if expected == "" {
		return c.rdb.SetNX(ctx, cursorRoundPrefix+id, cursorReceipt(owner), cursorReceiptTTL).Result()
	}
	n, err := claimCursorRoundScript.Run(ctx, c.rdb, []string{cursorRoundPrefix + id}, expected, cursorReceipt(owner), cursorReceiptTTL.Milliseconds()).Int()
	return n == 1, err
}

func (c *gatewayCache) AllowCursorHistoryRetry(ctx context.Context, id, owner, replacement string) (bool, error) {
	if owner == "" || replacement == "" || owner == replacement {
		return false, nil
	}
	n, err := claimCursorRoundScript.Run(ctx, c.rdb, []string{cursorRoundPrefix + id}, cursorReceipt(owner), replacement, cursorReceiptTTL.Milliseconds()).Int()
	return n == 1, err
}
