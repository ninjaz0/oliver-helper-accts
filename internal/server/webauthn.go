package server

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

type relyingParty struct{ Origin, ID string }

// Never take the RP or its port from Host, Origin or forwarding headers.
func (s *Server) relyingParty(r *http.Request) (relyingParty, bool) {
	raw := strings.TrimSpace(s.publicURL)
	if raw == "" {
		addr, ok := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr)
		if !ok || !addr.IP.IsLoopback() {
			return relyingParty{}, false
		}
		raw = "http://localhost:" + strconv.Itoa(addr.Port)
		if r.TLS != nil {
			raw = "https" + raw[4:]
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Hostname() == "" || net.ParseIP(u.Hostname()) != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" && u.Path != "/" {
		return relyingParty{}, false
	}
	id := strings.ToLower(u.Hostname())
	if u.Scheme != "https" && !(u.Scheme == "http" && id == "localhost") {
		return relyingParty{}, false
	}
	origin := u.Scheme + "://" + id
	if port := u.Port(); port != "" && !(u.Scheme == "https" && port == "443" || u.Scheme == "http" && port == "80") {
		origin += ":" + port
	}
	return relyingParty{origin, id}, true
}

type ceremony struct {
	Purpose, Session, Tenant, Challenge string
	sequence                            uint64
	Version                             int64
	RP                                  relyingParty
	Expires                             time.Time
}

// A restart discards outstanding prompts. The attempt id is separate from
// the challenge seen by the authenticator. No browser sessions are stored here.
type ceremonies struct {
	mu      sync.Mutex
	pending map[string]ceremony
	next    uint64
}

func (c *ceremonies) issue(v ceremony, now time.Time) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending == nil {
		c.pending = make(map[string]ceremony)
	}
	// Anonymous conditional requests must not crowd out password or session
	// prompts, even when many users are behind the same proxy.
	anonymous := v.Purpose == "login"
	var oldest string
	count := 0
	for id, old := range c.pending {
		if !now.Before(old.Expires) {
			delete(c.pending, id)
			continue
		}
		if (old.Purpose == "login") != anonymous {
			continue
		}
		count++
		if anonymous && (oldest == "" || old.sequence < c.pending[oldest].sequence) {
			oldest = id
		}
	}
	if count >= 4096 {
		if !anonymous {
			return ""
		}
		delete(c.pending, oldest)
	}
	c.next++
	v.sequence = c.next
	id := store.NewSecret()
	v.Expires = now.Add(5 * time.Minute)
	c.pending[id] = v
	return id
}
func (c *ceremonies) take(id string, now time.Time) (ceremony, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.pending[id]
	delete(c.pending, id)
	return v, ok && now.Before(v.Expires)
}

type webCredential struct {
	Attempt           string `json:"attempt"`
	ID                string `json:"id"`
	Type              string `json:"type"`
	ClientData        string `json:"clientData"`
	AuthenticatorData string `json:"authenticatorData"`
	PublicKey         string `json:"publicKey"`
	Signature         string `json:"signature"`
	UserHandle        string `json:"userHandle"`
	Label             string `json:"label"`
}

var web64 = base64.RawURLEncoding.Strict()

func decodeWeb(s string) []byte {
	b, err := web64.DecodeString(s)
	if err != nil || web64.EncodeToString(b) != s {
		return nil
	}
	return b
}

// WebAuthn §7.1 and §7.2. No extensions are requested. If an authenticator
// supplies extension data it is included in the signature, never interpreted.
func (v ceremony) check(in webCredential) (auth, client []byte, ok bool) {
	var data struct {
		Type, Challenge, Origin, TopOrigin string
		CrossOrigin                        bool
	}
	kind := "webauthn.get"
	create := v.Purpose == "create"
	if create {
		kind = "webauthn.create"
	}
	client = decodeWeb(in.ClientData)
	auth = decodeWeb(in.AuthenticatorData)
	rpHash := sha256.Sum256([]byte(v.RP.ID))
	if in.Type != "public-key" || json.Unmarshal(client, &data) != nil || data.Type != kind || data.Challenge != v.Challenge || data.Origin != v.RP.Origin || data.CrossOrigin || data.TopOrigin != "" || len(auth) < 37 || !bytes.Equal(rpHash[:], auth[:32]) {
		return nil, nil, false
	}
	flags := auth[32]
	if flags&5 != 5 || flags&0x10 != 0 && flags&8 == 0 || (flags&0x40 != 0) != create {
		return nil, nil, false
	}
	id := decodeWeb(in.ID)
	if len(id) == 0 || len(id) > 1023 {
		return nil, nil, false
	}
	end := 37
	if create {
		if len(auth) < 55 || int(binary.BigEndian.Uint16(auth[53:55])) != len(id) || len(auth) < 55+len(id) || !bytes.Equal(auth[55:55+len(id)], id) {
			return nil, nil, false
		}
		key := coseKey(decodeWeb(in.PublicKey))
		if key == nil || !bytes.HasPrefix(auth[55+len(id):], key) {
			return nil, nil, false
		}
		end = 55 + len(id) + len(key)
	}
	if (flags&0x80 != 0) != (len(auth) > end) {
		return nil, nil, false
	}
	return auth, client, true
}

// Compare the SPKI against the CTAP2 canonical COSE_Key embedded in the
// attested credential data. Only two fixed map layouts are accepted.
func coseKey(der []byte) []byte {
	key, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil
	}
	switch k := key.(type) {
	case *ecdsa.PublicKey:
		if k.Curve != elliptic.P256() {
			return nil
		}
		// kty EC2, alg ES256, crv P-256, x, y.
		b := []byte{0xa5, 1, 2, 3, 0x26, 0x20, 1, 0x21, 0x58, 32}
		b = append(b, k.X.FillBytes(make([]byte, 32))...)
		b = append(b, 0x22, 0x58, 32)
		return append(b, k.Y.FillBytes(make([]byte, 32))...)
	case *rsa.PublicKey:
		if k.N.BitLen() < 2048 || k.N.BitLen() > 4096 || k.E < 3 || k.E%2 == 0 {
			return nil
		}
		// kty RSA, alg RS256, n, e.
		b := []byte{0xa4, 1, 3, 3, 0x39, 1, 0, 0x20, 0x59}
		b = binary.BigEndian.AppendUint16(b, uint16(k.Size()))
		b = append(b, k.N.Bytes()...)
		e := big.NewInt(int64(k.E)).Bytes()
		b = append(b, 0x21, 0x40+byte(len(e)))
		return append(b, e...)
	}
	return nil
}

func (v ceremony) verify(in webCredential, o store.PasskeyOwner, auth, client []byte) bool {
	// A discoverable login has no account hint. With an allow-list some
	// authenticators omit the handle; if supplied it must always match.
	if v.Tenant != "" && (v.Tenant != o.ID || v.Version != o.Version) || (v.Tenant == "" || in.UserHandle != "") && string(decodeWeb(in.UserHandle)) != o.ID {
		return false
	}
	key, err := x509.ParsePKIXPublicKey(o.PublicKey)
	if err != nil {
		return false
	}
	clientHash := sha256.Sum256(client)
	digest := sha256.Sum256(append(auth, clientHash[:]...))
	sig := decodeWeb(in.Signature)
	switch k := key.(type) {
	case *ecdsa.PublicKey:
		return k.Curve == elliptic.P256() && ecdsa.VerifyASN1(k, digest[:], sig)
	case *rsa.PublicKey:
		return rsa.VerifyPKCS1v15(k, crypto.SHA256, digest[:], sig) == nil
	}
	return false
}
