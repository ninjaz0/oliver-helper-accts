package oauth

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// ImportedAccount represents one normalized account parsed from Codex auth.json or sub2api JSON.
type ImportedAccount struct {
	Label       string
	ProxyURL    string
	Bundle      vault.TokenBundle
	UserInfo    UserInfo
	ATExpiresAt int64
}

// ParseImportedPayloads parses:
// 1. Codex auth.json: {"auth_mode":"chatgpt","tokens":{"access_token":...,"refresh_token":...,"id_token":...,"account_id":...}}
// 2. Flat / sub2api JSON object: {"access_token":...,"refresh_token":...} (snake_case or camelCase)
// 3. JSON array of either format, or {"accounts":[...]} wrapper.
func ParseImportedPayloads(raw string, now time.Time) ([]ImportedAccount, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("导入内容为空")
	}

	var entries []json.RawMessage
	switch trimmed[0] {
	case '[':
		if err := json.Unmarshal([]byte(trimmed), &entries); err != nil {
			return nil, errors.New("JSON 数组格式错误")
		}
	case '{':
		var wrapper struct {
			Accounts json.RawMessage `json:"accounts"`
		}
		if err := json.Unmarshal([]byte(trimmed), &wrapper); err != nil {
			return nil, errors.New("JSON 对象格式错误")
		}
		if wrapper.Accounts != nil {
			if err := json.Unmarshal(wrapper.Accounts, &entries); err != nil || len(entries) == 0 {
				return nil, errors.New("accounts 必须为非空数组")
			}
		} else {
			entries = []json.RawMessage{json.RawMessage(trimmed)}
		}
	default:
		return nil, errors.New("导入内容必须为有效的 JSON 对象或数组")
	}

	out := make([]ImportedAccount, 0, len(entries))
	// Reject duplicate refreshes before a caller can consume the same token twice.
	seenRT := make(map[string]int)
	for i, entry := range entries {
		item, err := parseOneImported(entry, now)
		if err != nil {
			return nil, fmt.Errorf("第 %d 条凭据无效: %w", i+1, err)
		}
		if item.Bundle.HasRefreshToken() {
			rt := item.Bundle.RefreshToken
			if first, ok := seenRT[rt]; ok {
				return nil, fmt.Errorf("第 %d 条与第 %d 条凭据的 refresh_token 重复", i+1, first)
			}
			seenRT[rt] = i + 1
		}
		out = append(out, item)
	}
	if len(out) == 0 {
		return nil, errors.New("未解析到任何有效凭据")
	}
	return out, nil
}

func parseOneImported(raw json.RawMessage, now time.Time) (ImportedAccount, error) {
	type tokenBlock struct {
		AccessToken      string `json:"access_token"`
		AccessTokenAlt   string `json:"accessToken"`
		RefreshToken     string `json:"refresh_token"`
		RefreshTokenAlt  string `json:"refreshToken"`
		IDToken          string `json:"id_token"`
		IDTokenAlt       string `json:"idToken"`
		AccountID        string `json:"account_id"`
		AccountIDAlt     string `json:"accountId"`
		ChatGPTAccountID string `json:"chatgpt_account_id"`
	}
	var doc struct {
		AuthMode    string      `json:"auth_mode"`
		Label       string      `json:"label"`
		Name        string      `json:"name"`
		Email       string      `json:"email"`
		PlanType    string      `json:"plan_type"`
		ProxyURL    string      `json:"proxy_url"`
		Tokens      *tokenBlock `json:"tokens"`
		Credentials *tokenBlock `json:"credentials"`
		tokenBlock
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return ImportedAccount{}, errors.New("JSON 对象或字段格式错误")
	}
	if err := ValidateProxyURL(doc.ProxyURL); err != nil {
		return ImportedAccount{}, fmt.Errorf("proxy_url: %w", err)
	}

	tb := doc.tokenBlock
	if doc.Tokens != nil {
		tb = *doc.Tokens
	} else if doc.Credentials != nil {
		tb = *doc.Credentials
	}
	at := firstNonEmpty(tb.AccessToken, tb.AccessTokenAlt)
	rt := firstNonEmpty(tb.RefreshToken, tb.RefreshTokenAlt)
	idTok := firstNonEmpty(tb.IDToken, tb.IDTokenAlt)
	accID := firstNonEmpty(tb.AccountID, tb.AccountIDAlt, tb.ChatGPTAccountID)

	if at == "" && rt == "" {
		return ImportedAccount{}, errors.New("缺少 access_token 和 refresh_token")
	}

	ui := ExtractUserInfo(idTok, at)
	if ui.Email == "" {
		ui.Email = strings.TrimSpace(doc.Email)
	}
	if ui.ChatGPTAccountID == "" {
		ui.ChatGPTAccountID = accID
	}
	if ui.PlanType == "" {
		ui.PlanType = strings.TrimSpace(doc.PlanType)
	}

	bundle := vault.TokenBundle{
		AuthMode:         firstNonEmpty(doc.AuthMode, "chatgpt"),
		AccessToken:      at,
		RefreshToken:     rt,
		IDToken:          idTok,
		ChatGPTAccountID: ui.ChatGPTAccountID,
	}
	return ImportedAccount{
		Label:       firstNonEmpty(doc.Label, doc.Name),
		ProxyURL:    strings.TrimSpace(doc.ProxyURL),
		Bundle:      bundle,
		UserInfo:    ui,
		ATExpiresAt: ExtractAccessTokenExp(at, 0, now),
	}, nil
}
