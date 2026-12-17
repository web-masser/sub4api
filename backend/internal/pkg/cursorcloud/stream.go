package cursorcloud

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

const maxEventBytes = 4 << 20

type event struct {
	id, name string
	data     []byte
}

// Dispatch only complete frames. An EOF in a partial event must not advance the resume cursor.
func readEvents(r io.Reader, handle func(event) error) error {
	s := bufio.NewScanner(r)
	s.Buffer(make([]byte, 8192), maxEventBytes)
	var e event
	size := 0
	for s.Scan() {
		line := s.Bytes()
		if len(line) == 0 {
			if len(e.data) > 0 {
				e.data = e.data[:len(e.data)-1]
				if err := handle(e); err != nil {
					return err
				}
			}
			e, size = event{}, 0
			continue
		}
		size += len(line) + 1
		if size > maxEventBytes {
			return errors.New("Cursor event is too large")
		}
		field, value, ok := bytes.Cut(line, []byte(":"))
		if !ok {
			continue
		}
		value = bytes.TrimPrefix(value, []byte(" "))
		switch string(field) {
		case "event":
			e.name = string(value)
		case "id":
			if len(value) <= 1024 && !bytes.ContainsAny(value, "\r\n\x00") {
				e.id = string(value)
			}
		case "data":
			e.data = append(append(e.data, value...), '\n')
		}
	}
	if err := s.Err(); err != nil {
		return err
	}
	return io.EOF
}

func (r Run) Terminal() bool {
	switch r.Status {
	case "FINISHED", "ERROR", "CANCELLED", "EXPIRED":
		return true
	}
	return false
}

// Wait returns only the final reply for this exact run. Assistant/thinking/tool frames may be
// working notes rather than the answer; they cannot be retracted from an OpenAI token stream.
// pulse is called synchronously and may send a downstream SSE keepalive (never provider data).
func (c *Client) Wait(ctx context.Context, r Run, pulse func() error) (Run, error) {
	if !validID(r.AgentID) || !validID(r.ID) {
		return Run{}, errors.New("invalid Cursor run identity")
	}
	ready := func() bool {
		if !r.Terminal() {
			return false
		}
		return r.Status != "FINISHED" || (r.Result != nil && strings.TrimSpace(*r.Result) != "")
	}
	if ready() {
		return r, nil
	}
	var lastID string
	end := errors.New("end of Cursor stream")
	for attempt := 0; attempt < 2 && !r.Terminal(); attempt++ {
		resp, err := c.request(ctx, http.MethodGet, r.path()+"/stream", nil, "text/event-stream", lastID)
		var status *HTTPError
		if errors.As(err, &status) {
			if status.Status == http.StatusGone {
				break
			}
			return r, err
		}
		if err == nil {
			var protocolErr error
			err = readEvents(resp.Body, func(e event) error {
				if e.id != "" {
					lastID = e.id
				}
				switch e.name {
				case "result":
					var result struct {
						ID     string  `json:"runId"`
						Status string  `json:"status"`
						Text   *string `json:"text"`
					}
					if json.Unmarshal(e.data, &result) != nil || result.ID != r.ID {
						protocolErr = errors.New("invalid Cursor result identity")
						return end
					}
					r.Status, r.Result = result.Status, result.Text
					if !r.Terminal() {
						protocolErr = errors.New("invalid Cursor terminal status")
					}
					return end
				case "error", "response.failed":
					// Run streams can carry a structured provider error after the
					// HTTP 200. Never classify assistant text or a tool result.
					feedback := DecodeProviderError(http.StatusOK, e.data)
					if feedback.Exhausted() || feedback.RateLimited() || feedback.OnDemandRequired {
						if c.OnHTTPError != nil {
							c.OnHTTPError(feedback)
						}
						protocolErr = feedback
					}
					return end
				case "done":
					return end // without a result, consult durable state
				}
				if pulse != nil {
					if protocolErr = pulse(); protocolErr != nil {
						return end
					}
				}
				return nil
			})
			resp.Body.Close()
			if protocolErr != nil {
				return r, protocolErr
			}
			if ready() {
				return r, nil
			}
			if errors.Is(err, end) {
				break
			}
		}
		if ctx.Err() != nil {
			return r, ctx.Err()
		}
		if attempt == 0 {
			if err := waitInterval(ctx, 200*time.Millisecond); err != nil {
				return r, err
			}
		}
	}
	for {
		var current Run
		if err := c.json(ctx, http.MethodGet, r.path(), nil, &current); err != nil {
			return r, err
		}
		if current.ID != r.ID || current.AgentID != r.AgentID {
			return r, errors.New("invalid Cursor polled run identity")
		}
		if r.Terminal() && current.Status != r.Status {
			return r, errors.New("Cursor returned a conflicting status for a terminal run")
		}
		r = current
		if ready() {
			return r, nil
		}
		switch strings.TrimSpace(r.Status) {
		case "CREATING", "RUNNING", "WAITING_FOR_BACKGROUND_WORK":
		default:
			return r, errors.New("Cursor run has no usable terminal result")
		}
		if pulse != nil {
			if err := pulse(); err != nil {
				return r, err
			}
		}
		if err := waitInterval(ctx, 2*time.Second); err != nil {
			return r, err
		}
	}
}
