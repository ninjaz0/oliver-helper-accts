package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
)

type renewal struct {
	OpID        string `json:"opId"`
	Stage       string `json:"stage"`
	Server      string `json:"serverUrl"`
	Fingerprint string `json:"fingerprint"`
	Previous    string `json:"previousFingerprint"`
	Device      string `json:"deviceId"`
	Tenant      string `json:"tenantId"`
}

var errRenewUnknown = errors.New("续期结果尚未核实，候选证书已保留，请核实原设备与租户后重试")

func RenewIdentity(ctx context.Context, server string, hc *http.Client, path string) (string, error) {
	return renewBound(ctx, server, hc, path, "", "")
}
func (c *Core) RenewCLI(ctx context.Context, server string, hc *http.Client) (string, error) {
	c.mu.Lock()
	device, tenant := c.cfg.DeviceID, c.cfg.TenantID
	c.mu.Unlock()
	return renewBound(ctx, server, hc, c.identityPath, device, tenant)
}

// Only a positive response for this exact certificate authorizes publication.
// An HTTP error, timeout or a missing journal cannot prove non-submission.
func renewBound(ctx context.Context, server string, hc *http.Client, path, device, tenant string) (string, error) {
	server = strings.TrimRight(server, "/")
	pending := path + ".pending"
	journal := pending + ".json"
	_, live, err := LoadOrCreateIdentity(path, false)
	if err != nil {
		return "", err
	}
	meta, err := readOptionalFile(journal)
	if err != nil {
		return "", err
	}
	raw, err := readOptionalFile(pending)
	if err != nil {
		return "", err
	}
	var m renewal
	stage := func(s string) error {
		m.Stage = s
		b, e := json.Marshal(m)
		if e != nil {
			return e
		}
		return atomicWriteFile(journal, b, 0600)
	}
	finish := func() (string, error) {
		if err := removeFile(pending); err != nil {
			return "", err
		}
		return m.Fingerprint, removeFile(journal)
	}
	if meta != nil {
		if json.Unmarshal(meta, &m) != nil || m.OpID == "" || m.Server != server || m.Device != device || m.Tenant != tenant || m.Fingerprint == "" || live != m.Previous && live != m.Fingerprint {
			return "", errRenewUnknown
		}
		if raw != nil {
			_, fp, e := LoadOrCreateIdentity(pending, false)
			if e != nil || fp != m.Fingerprint {
				return "", errRenewUnknown
			}
		}
		switch m.Stage {
		case "published":
			if live != m.Fingerprint {
				return "", errRenewUnknown
			}
			return finish()
		case "prepared":
			if live != m.Previous {
				return "", errRenewUnknown
			}
			if _, e := finish(); e != nil {
				return "", e
			}
			meta = nil
		case "maybe_submitted":
			if device == "" || tenant == "" || raw == nil {
				return "", errRenewUnknown
			}
			cert, _, e := LoadOrCreateIdentity(pending, false)
			tr, ok := hc.Transport.(*http.Transport)
			if e != nil || !ok || tr.TLSClientConfig == nil || !strings.HasPrefix(server, "https://") {
				return "", errRenewUnknown
			}
			probe := tr.Clone()
			probe.TLSClientConfig.Certificates = []tls.Certificate{cert}
			probe.TLSClientConfig.GetClientCertificate = nil
			probe.TLSClientConfig.ClientSessionCache = nil
			defer probe.CloseIdleConnections()
			state, e := FetchRemoteDeviceState(ctx, server, &http.Client{Transport: probe, Timeout: hc.Timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }})
			if e != nil || state.DeviceID != device || state.TenantID != tenant {
				return "", errRenewUnknown
			}
			if err = stage("verified_submitted"); err != nil {
				return "", err
			}
		case "verified_submitted":
		default:
			return "", errRenewUnknown
		}
	} else if raw != nil {
		return "", errRenewUnknown
	}
	if meta == nil {
		material, pub, _, fp, e := GenerateIdentityPEM()
		if e != nil {
			return "", e
		}
		raw = material
		m = renewal{OpID: rand.Text(), Server: server, Fingerprint: fp, Previous: live, Device: device, Tenant: tenant}
		if err = stage("prepared"); err != nil {
			return "", err
		}
		if err = atomicCreateFile(pending, raw); err != nil {
			return "", err
		}
		body, _ := json.Marshal(map[string]string{"newCertPem": pub})
		req, e := http.NewRequestWithContext(ctx, http.MethodPost, server+"/agent/v1/cert/renew", bytes.NewReader(body))
		if e != nil {
			return "", e
		}
		req.Header.Set("Content-Type", "application/json")
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if err = stage("maybe_submitted"); err != nil {
			return "", err
		}
		// A standard transport that failed during dial before obtaining
		// any connection could not have sent this POST, even across retries.
		var connected atomic.Bool
		trace := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }}
		req = req.WithContext(httptrace.WithClientTrace(ctx, trace))
		resp, e := hc.Do(req)
		if e != nil {
			if !connected.Load() && standardTransport(hc) {
				if err = stage("prepared"); err != nil {
					return "", err
				}
				return "", errors.New("无法连接续期服务器，请检查网络后重新续期")
			}
			return "", errRenewUnknown
		}
		defer resp.Body.Close()
		var reply struct {
			OK          bool
			Fingerprint string
		}
		data, e := io.ReadAll(io.LimitReader(resp.Body, 4097))
		if e != nil || len(data) > 4096 || resp.StatusCode != http.StatusOK || json.Unmarshal(data, &reply) != nil || !reply.OK || reply.Fingerprint != fp {
			return "", errRenewUnknown
		}
		if err = stage("verified_submitted"); err != nil {
			return "", err
		}
	}
	if live != m.Fingerprint {
		candidate, e := tls.X509KeyPair(raw, raw)
		if e != nil || certFingerprint(candidate) != m.Fingerprint {
			return "", errRenewUnknown
		}
		if err = ReplaceIdentityPEM(path, raw); err != nil {
			return "", err
		}
	}
	if err = stage("published"); err != nil {
		return "", err
	}
	return finish()
}

func standardTransport(hc *http.Client) bool {
	_, ok := hc.Transport.(*http.Transport)
	return ok || hc.Transport == nil
}
