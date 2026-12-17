package cursorincluded

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
)

// Use a synthetic 1x1 PNG, never a user's attachment.
const testImagePNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+a10kAAAAASUVORK5CYII="

func TestIncludedSendCarriesImageOutsidePromptText(t *testing.T) {
	tests := []struct {
		name      string
		responses bool
		body      string
	}{
		{
			name: "chat_completions",
			body: `{"model":"grok-4.7","messages":[{"role":"user","content":[{"type":"text","text":"这是什么？"},{"type":"image_url","image_url":{"url":"data:image/png;base64,` + testImagePNG + `"}}]}]}`,
		},
		{
			name:      "responses",
			responses: true,
			body:      `{"model":"grok-4.7","input":[{"role":"user","content":[{"type":"input_text","text":"这是什么？"},{"type":"input_image","image_url":"data:image/png;base64,` + testImagePNG + `"}]}]}`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sends := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/sdk.v1.SdkAgentService/CreateAgent":
					_, _ = io.WriteString(w, `{"agentId":"image-test"}`)
				case "/sdk.v1.SdkAgentService/Send":
					sends++
					raw, err := io.ReadAll(r.Body)
					if err != nil || len(raw) < 5 || int(binary.BigEndian.Uint32(raw[1:5])) != len(raw)-5 {
						t.Error("invalid SDK Send frame")
						http.Error(w, "invalid frame", http.StatusBadRequest)
						return
					}
					var send struct {
						Message struct {
							Text   string            `json:"text"`
							Images []json.RawMessage `json:"images"`
						} `json:"message"`
					}
					if err := json.Unmarshal(raw[5:], &send); err != nil {
						t.Error(err)
					}
					if len(send.Message.Images) != 1 || strings.Contains(send.Message.Text, testImagePNG) {
						t.Error("expected an image attachment, not a base64 text prompt")
					}
					var sdkImage struct {
						Data struct {
							Data     string `json:"data"`
							MIMEType string `json:"mimeType"`
						} `json:"data"`
					}
					if err := json.Unmarshal(send.Message.Images[0], &sdkImage); err != nil {
						t.Error(err)
					}
					if sdkImage.Data.Data != testImagePNG || sdkImage.Data.MIMEType != "image/png" {
						t.Errorf("SDK image data/MIME type mismatch: %+v", sdkImage.Data)
					}
					w.Header().Set("Content-Type", "application/connect+json")
					writeFrame(w, 0, []byte(`{"result":{"status":"FINISHED","result":{"result":"ok","usage":{"inputTokens":10,"outputTokens":2,"totalTokens":12}}}}`))
					writeFrame(w, 2, []byte(`{}`))
				case "/sdk.v1.SdkAgentService/CloseAgent":
					_, _ = io.WriteString(w, `{}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			req, err := cursorcloud.ParseInference([]byte(tc.body), tc.responses, "grok-4.7")
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := runAt(context.Background(), bridgeEndpoint{url: srv.URL, token: "test", http: srv.Client()}, "test", req.Agent, nil, nil); err != nil {
				t.Fatal(err)
			}
			if sends != 1 {
				t.Fatalf("expected exactly one Send, got %d", sends)
			}
		})
	}
}
