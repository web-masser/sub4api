package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/MACOS-DO/sub4api/internal/service"
)

func findKyon888EmailRecord(ctx context.Context, emails *EmailManagementHandler, acct *service.Account, email string) (*EmailRecord, error) {
	if emails == nil {
		return nil, errors.New("邮箱管理模块未初始化")
	}
	candidates := make([]string, 0, 4)
	appendCandidate := func(value string) {
		value = strings.TrimSpace(value)
		if value == "" {
			return
		}
		for _, existing := range candidates {
			if strings.EqualFold(existing, value) {
				return
			}
		}
		candidates = append(candidates, value)
	}
	appendCandidate(email)
	if acct != nil {
		appendCandidate(acct.Name)
		if pi, ok := acct.Extra["pickup_info"].(string); ok {
			appendCandidate(strings.Split(pi, "----")[0])
		}
		if email, ok := acct.Extra["email"].(string); ok {
			appendCandidate(email)
		}
		if email, ok := acct.Credentials["email"].(string); ok {
			appendCandidate(email)
		}
	}

	for _, cand := range candidates {
		records, _ := emails.FindByEmail(ctx, cand)
		for _, rec := range records {
			if rec.Type == emailTypeKyon888 && strings.TrimSpace(rec.Email) != "" {
				return &rec, nil
			}
		}
	}
	return nil, fmt.Errorf("未找到该账号的 kyon888 邮箱记录（已尝试: %s），请先在邮箱管理中导入该账号邮箱", strings.Join(candidates, ", "))
}

func buildKyon888AccountExtra(credentials kyon888Credentials, email string) map[string]any {
	extra := map[string]any{
		"email":         email,
		"auth_provider": emailTypeKyon888,
		"import_source": emailTypeKyon888,
		"pickup_group":  emailTypeKyon888,
		"pickup_method": emailTypeKyon888,
		"pickup_info":   email,
	}
	if credentials.Phone != "" {
		extra["phone"] = credentials.Phone
	}
	if credentials.ChatGPTAccountID != "" {
		extra["chatgpt_account_id"] = credentials.ChatGPTAccountID
	}
	if credentials.OaiDID != "" {
		extra["oai_did"] = credentials.OaiDID
	}
	if credentials.Plus1MFree != "" {
		extra["plus_1m_free"] = credentials.Plus1MFree
	}
	if credentials.Promo != "" {
		var decoded any
		if json.Unmarshal([]byte(credentials.Promo), &decoded) == nil {
			extra["promo"] = decoded
		} else {
			extra["promo"] = credentials.Promo
		}
	}
	return extra
}

func persistKyon888TokensForAccount(
	ctx context.Context,
	admin service.AdminService,
	invalidator service.TokenCacheInvalidator,
	accountID int64,
	credentials kyon888Credentials,
) error {
	if admin == nil {
		return errors.New("账号管理服务未初始化")
	}
	credentials = enrichKyon888Credentials(credentials)
	email := strings.TrimSpace(credentials.Email)
	if email == "" {
		return errors.New("kyon888 authorization did not provide an email")
	}
	if !credentials.hasAccessToken() {
		return errors.New("kyon888 authorization did not provide an access_token")
	}
	credentials.Email = email

	account, err := admin.GetAccount(ctx, accountID)
	if err != nil {
		return err
	}
	if account == nil || account.Platform != service.PlatformOpenAI || !account.IsOAuth() {
		return errors.New("仅支持 openai 平台的 OAuth 账号重新授权")
	}

	extra := buildKyon888AccountExtra(credentials, email)
	if err := service.ValidateOpenAILongContextBillingExtra(service.PlatformOpenAI, extra); err != nil {
		return err
	}

	unlock := service.AcquireOAuth401StateLock(accountID)
	defer unlock()

	updated, err := admin.UpdateAccount(ctx, accountID, &service.UpdateAccountInput{
		Type:        service.AccountTypeOAuth,
		Credentials: credentials.accountCredentials(),
		Status:      service.StatusActive,
	})
	if err != nil {
		return err
	}
	if err := admin.UpdateAccountExtra(ctx, accountID, extra); err != nil {
		return err
	}
	if cleared, err := admin.ClearAccountError(ctx, accountID); err != nil {
		return err
	} else if cleared != nil {
		updated = cleared
	}
	if sched, err := admin.SetAccountSchedulable(ctx, accountID, true); err != nil {
		return err
	} else if sched != nil {
		updated = sched
	}
	if invalidator != nil && updated != nil && updated.IsOAuth() {
		if err := invalidator.InvalidateToken(ctx, updated); err != nil {
			return err
		}
	}
	return nil
}
