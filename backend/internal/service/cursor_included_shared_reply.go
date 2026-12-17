package service

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorincluded"
	"github.com/MACOS-DO/sub4api/internal/pkg/cursorkeys"
)

// The reply lease is independent from the 24h one-shot tool receipt. A
// missing reply is NEVER permission to take another already claimed batch.
type cursorReplyStore interface {
	BeginCursorReply(context.Context, string, string, time.Duration) (string, error)
	LoadCursorReply(context.Context, string) (string, error)
	FinishCursorReply(context.Context, string, string, string, time.Duration) (bool, error)
}

func (k cursorReplyKey) sharedID() string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%d:%x", k.caller, k.batch))))
}

func cursorSharedAccount(value string) int64 {
	kind, tail, ok := strings.Cut(value, ":")
	if !ok || (kind != "pending" && kind != "sealed" && kind != "advanced") {
		return 0
	}
	id, _, ok := strings.Cut(tail, "_")
	n, err := strconv.ParseInt(id, 10, 64)
	if !ok || err != nil || n <= 0 {
		return 0
	}
	return n
}

type cursorReplyLease struct {
	store cursorReplyStore
	req   cursorReplyRequest
	id    string
	scope string
	owner string
}

func newCursorReplyLease(store cursorReplyStore, key cursorReplyKey, req cursorReplyRequest) cursorReplyLease {
	id := key.sharedID()
	raw, _ := json.Marshal([]any{id, req.account, req.user, req.group, req.responses, req.stream, req.model, req.public, req.body})
	scope := fmt.Sprintf("%d_%x_", req.account, sha256.Sum256(raw))
	return cursorReplyLease{store: store, req: req, id: id, scope: scope, owner: "pending:" + scope + rand.Text()}
}

// Use the actual configured credential, not its public fingerprint. Each
// receipt has a distinct key and authentication binds the entire request.
func (l cursorReplyLease) cipher(secret string) (cipher.AEAD, error) {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("cursor-included-reply-v1:" + l.scope))
	block, err := aes.NewCipher(mac.Sum(nil))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

// Authenticate the progress marker separately from final text. A retry can
// learn that this exact continuation advanced, never the next command, its
// arguments, or the result of any subsequent request.
func (l cursorReplyLease) progressMAC(secret, ref string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("cursor-included-advanced-v1:" + l.scope + ref))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (l cursorReplyLease) finish(ctx context.Context, keys []cursorkeys.Config, credential string, payload []byte, nextRef string) {
	var value string
	if nextRef != "" {
		// Correlate a retry with the NEXT call, but never persist its
		// arguments, reconstruct its response or send the operation twice.
		value = "advanced:" + l.scope + nextRef
		if l.req.responses && l.req.stream {
			for _, cfg := range keys {
				if cfg.Key != "" && cfg.ID() == credential {
					value += ":" + l.progressMAC(cfg.Key, nextRef)
					break
				}
			}
		}
	} else if len(payload) > 0 && len(payload) <= cursorReplyLimit {
		for _, cfg := range keys {
			if cfg.ID() != credential || cfg.Key == "" {
				continue
			}
			if box, err := l.cipher(cfg.Key); err == nil {
				sealed := box.Seal(nil, nil, payload, []byte(l.scope))
				value = "sealed:" + l.scope + credential + "_" + base64.RawURLEncoding.EncodeToString(sealed)
			}
			break
		}
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if ok, err := l.store.FinishCursorReply(ctx, l.id, l.owner, value, cursorReplyTTL); !ok || err != nil {
		slog.WarnContext(ctx, "Cursor Included reply lease expired or unavailable")
	}
}

type cursorReplayBlocked struct {
	state   string
	nextRef string
}

func (e *cursorReplayBlocked) Error() string {
	if e.nextRef != "" && e.state == "next_tool_issued" {
		return "this tool batch was already accepted; submit the result for next batch " + e.nextRef + " and do not rerun the previous tool"
	}
	return cursorincluded.ErrRoundClaimed.Error()
}
func (e *cursorReplayBlocked) Unwrap() error { return cursorincluded.ErrRoundClaimed }

func (l cursorReplyLease) open(value string, keys []cursorkeys.Config) (*cursorReplyEntry, error) {
	if progress, ok := strings.CutPrefix(value, "advanced:"+l.scope); ok {
		ref, signature, signed := strings.Cut(progress, ":")
		if _, err := strconv.ParseUint(ref, 16, 64); err != nil || len(ref) != 16 {
			return nil, cursorincluded.ErrRoundClaimed
		}
		if !signed {
			return nil, &cursorReplayBlocked{state: "next_tool_issued", nextRef: ref}
		}
		if l.req.responses && l.req.stream && len(signature) == base64.RawURLEncoding.EncodedLen(sha256.Size) {
			for _, cfg := range keys {
				if cfg.Key == "" || !hmac.Equal([]byte(signature), []byte(l.progressMAC(cfg.Key, ref))) {
					continue
				}
				e := &cursorReplyEntry{request: l.req, credential: cfg.ID(), nextRef: ref, done: make(chan struct{}), expires: time.Now().Add(cursorReplyTTL)}
				close(e.done)
				return e, nil
			}
		}
		return nil, &cursorReplayBlocked{state: "reply_unverified"}
	}
	if value == "" {
		return nil, &cursorReplayBlocked{state: "reply_unavailable"}
	}
	rest, matched := strings.CutPrefix(value, "sealed:"+l.scope)
	if !matched {
		return nil, &cursorReplayBlocked{state: "request_changed"}
	}
	credential, body, ok := strings.Cut(rest, "_")
	if !ok || len(body) > base64.RawURLEncoding.EncodedLen(cursorReplyLimit+64) {
		return nil, cursorincluded.ErrRoundClaimed
	}
	for _, cfg := range keys {
		if cfg.ID() != credential || cfg.Key == "" {
			continue
		}
		box, err := l.cipher(cfg.Key)
		sealed, decodeErr := base64.RawURLEncoding.DecodeString(body)
		if err != nil || decodeErr != nil {
			break
		}
		payload, err := box.Open(nil, nil, sealed, []byte(l.scope))
		if err != nil || len(payload) == 0 || len(payload) > cursorReplyLimit {
			break
		}
		e := &cursorReplyEntry{request: l.req, credential: credential, payload: payload, done: make(chan struct{}), expires: time.Now().Add(cursorReplyTTL)}
		close(e.done)
		return e, nil
	}
	return nil, &cursorReplayBlocked{state: "reply_unverified"}
}

// Only a request with a valid unclaimed checkpoint may elect a writer.
// A duplicate on another instance waits for that writer without taking a
// second upstream lease, opening a new stream or returning another usage.
func (l cursorReplyLease) acquire(ctx context.Context, claimed bool, keys []cursorkeys.Config) (*cursorReplyEntry, error) {
	var value string
	var err error
	if claimed {
		value, err = l.store.LoadCursorReply(ctx, l.id)
	} else {
		value, err = l.store.BeginCursorReply(ctx, l.id, l.owner, cursorRunDeadline+time.Minute)
		if err == nil && value == "" {
			return nil, nil
		}
	}
	for err == nil && strings.HasPrefix(value, "pending:"+l.scope) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
		value, err = l.store.LoadCursorReply(ctx, l.id)
	}
	if err != nil {
		return nil, cursorincluded.ErrRoundStore
	}
	return l.open(value, keys)
}
