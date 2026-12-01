package reauthorize

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestACLatestPickupEmptyMailbox(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodGet, r.Method)
		require.Equal(t, "/api/redeem/card_12898_00edf38546f318abd47a9cf5b8be8f9d/mail/latest", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"email":"volley_beliefs_9k@icloud.com",
			"code":null,
			"message":{
				"uid":null,
				"subject":"wdmail 邮箱提示",
				"from":"wdmail.top",
				"date":"2026-09-20 07:55:27",
				"html":"",
				"text":"当前 wdmail 邮箱没有可读取的邮件"
			},
			"retryAfterSeconds":null
		}`)
	}))
	defer server.Close()

	pickup := &ACLatestPickup{
		ResultToken: "card_12898_00edf38546f318abd47a9cf5b8be8f9d",
		Endpoint:    server.URL,
		Client:      server.Client(),
	}
	mails, err := pickup.FetchMails(context.Background(), time.Time{})
	require.NoError(t, err)
	require.Empty(t, mails)
}

func TestACLatestPickupUsesTextAndCode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"email":"mail@icloud.com",
			"code":"482917",
			"message":{
				"uid":12,
				"subject":"Your ChatGPT code",
				"from":"noreply@openai.com",
				"date":"2026-09-20 08:01:00",
				"html":"<p>ignore me</p>",
				"text":"Your verification code is 482917"
			}
		}`)
	}))
	defer server.Close()

	pickup := &ACLatestPickup{
		ResultToken: "card_test",
		Endpoint:    server.URL,
		Client:      server.Client(),
	}
	mails, err := pickup.FetchMails(context.Background(), time.Time{})
	require.NoError(t, err)
	require.Len(t, mails, 1)
	require.Equal(t, "12", mails[0].ID)
	require.Equal(t, "noreply@openai.com", mails[0].From)
	require.Contains(t, mails[0].Body, "验证码: 482917")
	require.Contains(t, mails[0].Body, "Your verification code is 482917")
	require.Equal(t, "482917", ExtractVerificationCode(mails[0].Body))
}
