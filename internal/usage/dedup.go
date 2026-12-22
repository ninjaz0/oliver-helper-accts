package usage

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"strings"
)

func lenEncode(parts ...string) []byte {
	var b []byte
	for _, part := range parts {
		b = binary.BigEndian.AppendUint32(b, uint32(len(part)))
		b = append(b, part...)
	}
	return b
}

// The v1 tuple is six signed big-endian 64-bit integers in TokenCounts order.
func canonTokens(t TokenCounts) string {
	var buf [48]byte
	for i, v := range [...]int64{t.Input, t.CachedInput, t.CacheWriteInput, t.Output, t.ReasoningOutput, t.ReportedTotal} {
		binary.BigEndian.PutUint64(buf[i*8:], uint64(v))
	}
	return string(buf[:])
}

func eventID(key []byte, domain, id string, tuples ...string) ([32]byte, error) {
	var eid [32]byte
	if len(key) != 32 || strings.TrimSpace(id) == "" {
		return eid, errors.New("usage: invalid key or identifier")
	}
	h := hmac.New(sha256.New, key)
	h.Write(lenEncode(domain, id))
	h.Write(lenEncode(tuples...))
	h.Sum(eid[:0])
	return eid, nil
}

func EventIDForResponse(dedupKey []byte, responseID string) ([32]byte, error) {
	return eventID(dedupKey, "codex-response-v1", responseID)
}

func EventIDForLegacy(dedupKey []byte, threadID string, total, last TokenCounts) ([32]byte, error) {
	return eventID(dedupKey, "codex-legacy-v1", threadID, canonTokens(total), canonTokens(last))
}

func EncodeEID(eid [32]byte) string { return hex.EncodeToString(eid[:]) }

func DecodeEID(s string) ([32]byte, error) {
	var eid [32]byte
	if len(s) != 64 || strings.ContainsAny(s, "ABCDEF") {
		return eid, errors.New("usage: invalid event ID")
	}
	if _, err := hex.Decode(eid[:], []byte(s)); err != nil {
		return [32]byte{}, errors.New("usage: invalid event ID")
	}
	return eid, nil
}

// Both wire EID domains are immutable. Resolve only an exact local match
// before constructing a response EID, without checkpointing its raw ID.
func (s *CodexParserState) duplicatesIdleLegacy(response string, logged int64, counts TokenCounts) bool {
	if s.IdleLegacy == nil && len(s.MatchedResponse) == 0 {
		return false
	}
	digest := sha256.Sum256([]byte(response))
	if len(s.MatchedResponse) > 0 {
		return hmac.Equal(s.MatchedResponse, digest[:])
	}
	p := s.IdleLegacy
	s.IdleLegacy = nil
	if p.ThreadID == "" || p.ThreadID != s.Meta.ThreadID || logged != p.LoggedMs || !counts.Equal(p.Last) {
		return false
	}
	s.MatchedResponse = digest[:]
	return true
}
