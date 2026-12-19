package oauth

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// JWTClaims captures standard and OpenAI-specific claims from id_token / access_token JWTs.
type JWTClaims struct {
	Sub        string            `json:"sub"`
	Email      string            `json:"email"`
	Exp        int64             `json:"exp"`
	Iat        int64             `json:"iat"`
	OpenAIAuth *OpenAIAuthClaims `json:"https://api.openai.com/auth,omitempty"`
}

// OpenAIAuthClaims is the nested claim object carried in ChatGPT/Codex tokens.
type OpenAIAuthClaims struct {
	ChatGPTAccountID string              `json:"chatgpt_account_id"`
	ChatGPTUserID    string              `json:"chatgpt_user_id"`
	ChatGPTPlanType  string              `json:"chatgpt_plan_type"`
	UserID           string              `json:"user_id"`
	POID             string              `json:"poid"`
	Organizations    []OrganizationClaim `json:"organizations"`
}

type OrganizationClaim struct {
	ID        string `json:"id"`
	Role      string `json:"role"`
	Title     string `json:"title"`
	IsDefault bool   `json:"is_default"`
}

// UserInfo summarizes identity metadata extracted from JWT claims.
type UserInfo struct {
	Email            string
	ChatGPTAccountID string
	ChatGPTUserID    string
	PlanType         string
	OrgID            string
	Exp              int64
}

// DecodeJWTClaims decodes the payload of a JWT without verifying its signature.
func DecodeJWTClaims(tok string) (*JWTClaims, error) {
	parts := strings.Split(strings.TrimSpace(tok), ".")
	if len(parts) != 3 {
		return nil, fmt.Errorf("invalid JWT segment count: %d", len(parts))
	}
	payload := parts[1]
	switch len(payload) % 4 {
	case 2:
		payload += "=="
	case 3:
		payload += "="
	}
	raw, err := base64.URLEncoding.DecodeString(payload)
	if err != nil {
		raw, err = base64.StdEncoding.DecodeString(payload)
		if err != nil {
			return nil, fmt.Errorf("decode jwt payload: %w", err)
		}
	}
	var c JWTClaims
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("parse jwt claims: %w", err)
	}
	return &c, nil
}

// ExtractUserInfo extracts identity and expiry information from id_token and access_token.
func ExtractUserInfo(idToken, accessToken string) UserInfo {
	var info UserInfo
	apply := func(c *JWTClaims) {
		if c == nil {
			return
		}
		if info.Email == "" && c.Email != "" {
			info.Email = c.Email
		}
		if c.OpenAIAuth != nil {
			if info.ChatGPTAccountID == "" {
				info.ChatGPTAccountID = c.OpenAIAuth.ChatGPTAccountID
			}
			if info.ChatGPTUserID == "" {
				info.ChatGPTUserID = firstNonEmpty(c.OpenAIAuth.ChatGPTUserID, c.OpenAIAuth.UserID)
			}
			if info.PlanType == "" {
				info.PlanType = c.OpenAIAuth.ChatGPTPlanType
			}
			if info.OrgID == "" {
				for _, org := range c.OpenAIAuth.Organizations {
					if org.IsDefault {
						info.OrgID = org.ID
						break
					}
				}
				if info.OrgID == "" && len(c.OpenAIAuth.Organizations) > 0 {
					info.OrgID = c.OpenAIAuth.Organizations[0].ID
				}
				if info.OrgID == "" {
					info.OrgID = c.OpenAIAuth.POID
				}
			}
		}
	}

	if idToken != "" {
		if c, err := DecodeJWTClaims(idToken); err == nil {
			apply(c)
		}
	}
	if accessToken != "" {
		if c, err := DecodeJWTClaims(accessToken); err == nil {
			apply(c)
			if c.Exp > 0 {
				info.Exp = c.Exp
			}
		}
	}
	return info
}

// ExtractAccessTokenExp returns the access_token JWT exp if available, or falls back to now + expiresIn.
func ExtractAccessTokenExp(accessToken string, expiresIn int64, now time.Time) int64 {
	if accessToken != "" {
		if c, err := DecodeJWTClaims(accessToken); err == nil && c.Exp > 0 {
			return c.Exp
		}
	}
	if expiresIn > 0 {
		return now.Unix() + expiresIn
	}
	return 0
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
