package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/apicompat"
	"github.com/MACOS-DO/sub4api/internal/pkg/cursorincluded"
	"github.com/MACOS-DO/sub4api/internal/pkg/cursorkeys"
	"github.com/gin-gonic/gin"
)

// Only completed text responses are replayable. Never reopen a receipt,
// cache a tool invocation or put plaintext response data into Redis.
const (
	cursorReplyTTL   = 5 * time.Minute
	cursorReplyLimit = 512 << 10
	cursorReplySlots = 128
)

type cursorReplyKey struct {
	caller int64
	batch  [32]byte
}

func cursorReplyKeyFor(caller int64, ids []string) cursorReplyKey {
	ordered := append([]string(nil), ids...)
	sort.Strings(ordered)
	raw, _ := json.Marshal(ordered)
	return cursorReplyKey{caller, sha256.Sum256(raw)}
}

type cursorReplyRequest struct {
	account   int64
	user      int64
	group     int64
	responses bool
	stream    bool
	model     string
	public    string
	body      [32]byte
}

// ParseInference has already validated the JSON. Preserve array order,
// strings and numeric precision; ignore only formatting and object key order.
func cursorReplyDigest(body []byte) [32]byte {
	var value any
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	if decoder.Decode(&value) == nil {
		// These transport annotations are never sent to the SDK. A proxy
		// can issue a fresh tracing ID for every retry of the same request.
		// Do not remove nested metadata inside tool arguments or results.
		if root, ok := value.(map[string]any); ok {
			if meta, ok := root["metadata"].(map[string]any); ok {
				for _, name := range []string{"request_id", "client_request_id", "trace_id", "span_id"} {
					delete(meta, name)
				}
				if len(meta) == 0 {
					delete(root, "metadata")
				}
			}
		}
		if normalized, err := json.Marshal(value); err == nil {
			return sha256.Sum256(normalized)
		}
	}
	return sha256.Sum256(body)
}

type cursorReplyEntry struct {
	request cursorReplyRequest
	done    chan struct{}
	// Written by the sole owner before closing done. Immutable afterwards.
	credential string
	payload    []byte
	nextRef    string // progress only, never the next tool response
	expires    time.Time
}

type cursorReplyCache struct {
	mu      sync.Mutex
	entries map[cursorReplyKey]*cursorReplyEntry
}

func (m *cursorReplyCache) account(key cursorReplyKey) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	if entry := m.entries[key]; entry != nil && (entry.expires.IsZero() || time.Now().Before(entry.expires)) {
		return entry.request.account
	}
	return 0
}

// Reserve before the key lease and SSE headers. Two requests that both saw
// an unclaimed checkpoint must not race to write two response.created events.
// A claimed Redis receipt can only join, never create a new owner.
func (m *cursorReplyCache) join(key cursorReplyKey, req cursorReplyRequest, claimed bool) (*cursorReplyEntry, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.entries[key]; e != nil {
		if !e.expires.IsZero() && !time.Now().Before(e.expires) {
			delete(m.entries, key)
		} else if e.request == req {
			return e, false
		} else {
			return nil, false
		}
	}
	if claimed || key.caller <= 0 || req.account <= 0 {
		return nil, false
	}
	if m.entries == nil {
		m.entries = make(map[cursorReplyKey]*cursorReplyEntry)
	}
	if len(m.entries) >= cursorReplySlots {
		var oldest cursorReplyKey
		var expiry time.Time
		for k, e := range m.entries {
			if !e.expires.IsZero() && (expiry.IsZero() || e.expires.Before(expiry)) {
				oldest, expiry = k, e.expires
			}
		}
		if expiry.IsZero() {
			return nil, false // capacity full: keep the normal Redis claim guard
		}
		delete(m.entries, oldest)
	}
	e := &cursorReplyEntry{request: req, done: make(chan struct{})}
	m.entries[key] = e
	return e, true
}

func (m *cursorReplyCache) finish(key cursorReplyKey, e *cursorReplyEntry, credential string, payload []byte, nextRef string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	defer close(e.done)
	if len(payload) == 0 && nextRef != "" && credential != "" && e.request.responses && e.request.stream {
		// Only wake current waiters. Later duplicates must recheck the
		// authenticated shared record, including its original expiry.
		e.credential, e.nextRef, e.expires = credential, nextRef, time.Now().Add(cursorReplyTTL)
		delete(m.entries, key)
		return
	}
	if len(payload) == 0 || len(payload) > cursorReplyLimit || credential == "" {
		delete(m.entries, key)
		return
	}
	e.payload, e.credential, e.expires = payload, credential, time.Now().Add(cursorReplyTTL)
	// Do not retain an evicted response in the timer closure.
	done := e.done
	time.AfterFunc(cursorReplyTTL, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if current := m.entries[key]; current != nil && current.done == done {
			delete(m.entries, key)
		}
	})
}

// Observe the exact wire frames, including original response and item IDs.
// Failed, partial and oversized responses are never published to waiters.
type cursorReplyWriter struct {
	gin.ResponseWriter
	wire     bytes.Buffer
	overflow bool
}

func (w *cursorReplyWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if !w.overflow {
		if err != nil || n != len(p) || len(p) > cursorReplyLimit-w.wire.Len() {
			w.overflow = true
			w.wire = bytes.Buffer{}
		} else {
			w.wire.Write(p)
		}
	}
	return n, err
}

func (w *cursorReplyWriter) WriteString(s string) (int, error) {
	return w.Write([]byte(s))
}

func (w *cursorReplyWriter) FlushError() error {
	return http.NewResponseController(w.ResponseWriter).Flush()
}

// A replay is delivery only: no upstream lease, no second usage submission.
func (s *OpenAIGatewayService) replayCursorReply(ctx context.Context, c *gin.Context, e *cursorReplyEntry, keys []cursorkeys.Config) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-e.done:
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if (len(e.payload) == 0 && e.nextRef == "") || !time.Now().Before(e.expires) {
		return cursorincluded.ErrRoundClaimed
	}
	for _, cfg := range keys {
		if cfg.ID() != e.credential {
			continue
		}
		c.Header("X-Should-Retry", "false")
		if e.nextRef != "" {
			if !e.request.responses || !e.request.stream || len(e.payload) != 0 {
				return cursorincluded.ErrRoundClaimed
			}
			// This POST has no final answer. Do not echo the next action,
			// invent a completed response, or emit a synthetic usage report.
			c.Header("X-Cursor-Replay-State", "next_tool_issued")
			c.Header("X-Cursor-Next-Batch-Ref", e.nextRef)
			s.newStreamHeaderWriter(c, nil)()
			o := newCursorOutput(c, e.request.public, true, time.Now())
			err := o.chunk(apicompat.ChatDelta{Role: "assistant"}, nil, nil)
			if err == nil {
				err = o.events([]apicompat.ResponsesStreamEvent{{
					Type: "response.incomplete", SequenceNumber: o.state.SequenceNumber,
					Response: &apicompat.ResponsesResponse{ID: o.id, Object: "response", CreatedAt: o.created,
						Model: o.model, Status: "incomplete", Output: []apicompat.ResponsesOutput{}},
				}})
			}
			if err != nil {
				MarkResponseCommitted(c)
				return err
			}
			slog.InfoContext(ctx, "Cursor Included duplicate tool result acknowledged", "request_id", cursorRequestID(ctx, c),
				"batch_ref", c.GetString(cursorBatchRefKey), "next_batch_ref", e.nextRef, "account_id", e.request.account)
			return nil
		}
		c.Header("X-Cursor-Replayed", "true")
		if e.request.stream {
			s.newStreamHeaderWriter(c, nil)()
		} else {
			c.Header("Content-Type", "application/json; charset=utf-8")
			c.Status(http.StatusOK)
		}
		n, err := c.Writer.Write(e.payload)
		if err == nil && n != len(e.payload) {
			err = io.ErrShortWrite
		}
		if err == nil && e.request.stream {
			err = http.NewResponseController(c.Writer).Flush()
		}
		if err != nil {
			MarkResponseCommitted(c)
			return err
		}
		slog.InfoContext(ctx, "Cursor Included duplicate response replayed",
			"request_id", cursorRequestID(ctx, c), "batch_ref", c.GetString(cursorBatchRefKey), "account_id", e.request.account)
		return nil
	}
	return cursorincluded.ErrRoundClaimed
}
