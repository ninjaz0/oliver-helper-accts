package redact

import (
	"strings"
	"testing"
)

func TestText(t *testing.T) {
	for _, s := range []string{"https://user:SECRET@proxy", "Bearer SECRET", "eyJab.SECRET.abc", "sk-SECRET", "rt_SECRET", "accts_d_SECRET", "accts_session=SECRET", "device-token=SECRET", "Authorization: Basic SECRET", "-----BEGIN EC PRIVATE KEY-----\nSECRET\n-----END EC PRIVATE KEY-----", `{\"access_token\":\"SECRET\"}`} {
		if strings.Contains(Text(s), "SECRET") {
			t.Error(s)
		}
	}
	for _, key := range []string{"refresh_token", "access_token", "id_token", "password", "client_secret", "code", "token", "state", "key"} {
		for _, s := range []string{"https://a/?" + key + "=SECRET", `{"` + key + `":"SECRET"}`} {
			if (key == "state" || key == "key") && s[0] == '{' {
				continue
			}
			if strings.Contains(Text(s), "SECRET") {
				t.Error(s)
			}
		}
	}
	s := strings.Repeat("普通日志 code review 403 ", 100)
	if Text(s) != s || Email("alice@gmail.com") != "a***@gmail.com" {
		t.Fatal("普通文本或邮箱处理错误")
	}
}

func TestDiagnosticFields(t *testing.T) {
	s := `status code: 502 exit code=2 {"at": "2026-01-02T03:04:05.001Z"}`
	if got := Text(s); got != s {
		t.Fatal(got)
	}
	for _, s := range []string{`code=123456`, `{"at":"SECRET"}`, `status code: SECRET`, `exit code=2SECRET`} {
		if got := Text(s); !strings.Contains(got, "[REDACTED]") || strings.Contains(got, "SECRET") {
			t.Fatal(got)
		}
	}
}
