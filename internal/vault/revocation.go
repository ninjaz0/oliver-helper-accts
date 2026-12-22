package vault

import (
	"encoding/json"
	"errors"
	"strings"
)

// A revocation job contains only what the existing logout request requires.
// Domain-separated AAD prevents substituting it for a live account bundle.
func (v *Vault) SealRevocation(id, token, proxy string) ([]byte, error) {
	if id == "" || strings.TrimSpace(token) == "" || token == PlaceholderRefreshToken {
		return nil, errors.New("incomplete revocation")
	}
	raw, err := json.Marshal(struct{ Token, Proxy string }{token, proxy})
	if err != nil {
		return nil, err
	}
	defer clear(raw)
	return v.seal(raw, []byte("accts/revoke/v1/"+id))
}

func (v *Vault) OpenRevocation(id string, sealed []byte) (string, string, error) {
	raw, err := v.open(sealed, []byte("accts/revoke/v1/"+id))
	if err != nil {
		return "", "", err
	}
	defer clear(raw)
	var item struct{ Token, Proxy string }
	if id == "" || json.Unmarshal(raw, &item) != nil || item.Token == "" || item.Token == PlaceholderRefreshToken {
		return "", "", errors.New("invalid revocation")
	}
	return item.Token, item.Proxy, nil
}
