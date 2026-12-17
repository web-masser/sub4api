package repository

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// Reply deduplication expires independently of the one-shot tool receipt.
const cursorReplyPrefix = "cursor:included:reply:v1:"

var beginCursorReplyScript = redis.NewScript(`
if redis.call("SET", KEYS[1], ARGV[1], "PX", ARGV[2], "NX") then return "" end
return redis.call("GET", KEYS[1])
`)

var finishCursorReplyScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) ~= ARGV[1] then return 0 end
if ARGV[2] == "" then return redis.call("DEL", KEYS[1]) end
redis.call("SET", KEYS[1], ARGV[2], "PX", ARGV[3])
return 1
`)

func validCursorReplyOwner(owner string) bool {
	token, ok := strings.CutPrefix(owner, "pending:")
	if !ok || token == "" {
		return false
	}
	for _, ch := range token {
		if !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '-' || ch == '_') {
			return false
		}
	}
	return true
}

// BeginCursorReply returns an empty string only to the elected writer.
// Polling an existing reply never extends its lifetime.
func (c *gatewayCache) BeginCursorReply(ctx context.Context, id, owner string, ttl time.Duration) (string, error) {
	if id == "" || !validCursorReplyOwner(owner) || ttl < time.Millisecond {
		return "", errors.New("invalid Cursor reply reservation")
	}
	return beginCursorReplyScript.Run(ctx, c.rdb, []string{cursorReplyPrefix + id}, owner, ttl.Milliseconds()).Text()
}

// Read-only lookups must not elect a new owner or refresh a TTL.
func (c *gatewayCache) LoadCursorReply(ctx context.Context, id string) (string, error) {
	value, err := c.rdb.Get(ctx, cursorReplyPrefix+id).Result()
	if errors.Is(err, redis.Nil) {
		return "", nil
	}
	return value, err
}

// FinishCursorReply publishes a terminal value or releases the writer's own
// reservation. A late writer cannot replace an expired or reassigned entry.
func (c *gatewayCache) FinishCursorReply(ctx context.Context, id, owner, value string, ttl time.Duration) (bool, error) {
	if id == "" || !validCursorReplyOwner(owner) || strings.HasPrefix(value, "pending:") || (value != "" && ttl < time.Millisecond) {
		return false, errors.New("invalid Cursor reply completion")
	}
	n, err := finishCursorReplyScript.Run(ctx, c.rdb, []string{cursorReplyPrefix + id}, owner, value, ttl.Milliseconds()).Int()
	return n == 1, err
}
