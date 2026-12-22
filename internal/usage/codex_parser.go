package usage

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
	"time"
)

const (
	BufSize                   = 64 << 10
	MaxEventLineBytes         = 256 << 10
	MaxSessionMetaBytes       = 2 << 20
	LegacyPendingIdleMs int64 = 30_000
)

type SessionMeta struct {
	ThreadID, RolloutID             string
	CreatorAccountID, CreatorUserID string
	Originator, CLIVersion          string
	ForkedFromID, ParentThreadID    string
	HasHistoryBase, IsDerived       bool
	TimestampMs                     int64
}

type PendingLegacyEvent struct {
	ThreadID, RolloutID string
	LoggedMs            int64
	Model, ServiceTier  string
	Total, Last         TokenCounts
	ObservedAtMs        int64
}

// CodexParserState is checkpointed together with the committed byte offset.
type CodexParserState struct {
	LedgerMode                LedgerMode
	MetaStatus                MetaStatus
	DiscardUntilLF            bool
	Meta                      SessionMeta
	CurrentModel, CurrentTier string
	PrevTotal                 *TokenCounts
	PendingLegacy             *PendingLegacyEvent
	// An idle flush may precede the matching response across a restart.
	IdleLegacy                                      *PendingLegacyEvent `json:",omitempty"`
	MatchedResponse                                 []byte              `json:",omitempty"`
	OversizeLines, UnknownFormatLines, AnomalyCount int64
}

type ParsedEvent struct {
	ResponseID, ThreadID, RolloutID             string
	LoggedMs                                    int64
	Model, ServiceTier                          string
	Source                                      int
	Tokens                                      TokenCounts
	TotalTokens                                 *TokenCounts
	CreatorAccountID, CreatorUserID, Originator string
	IsDerived                                   bool
}

type ParseResult struct {
	Events                      []ParsedEvent
	BytesConsumed               int64
	BudgetExhausted, EOFReached bool
}

// Codex uses a local timestamp, with hyphens instead of colons in the time.
var rolloutTimestamp = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}[-:]\d{2}[-:]\d{2}(?:\.\d+)?Z?-`)

func ParseFilenameIDs(filename string) (threadID, rolloutID string, isRevertSplit bool) {
	base := filename[strings.LastIndexAny(filename, "/\\")+1:]
	name, ok := strings.CutSuffix(base, ".jsonl")
	if !ok {
		return "", "", false
	}
	if suffix, ok := strings.CutPrefix(name, "rollout-"); ok {
		name = suffix[len(rolloutTimestamp.FindString(suffix)):]
	} else if !strings.Contains(name, "_") {
		return "", "", false
	}
	if t, r, ok := strings.Cut(name, "_"); ok {
		if t == "" || r == "" {
			return "", "", false
		}
		return t, r, true
	}
	return name, name, false
}

// fieldStart only scans the first fragment. Track structure and escaped quotes so
// strings or nested objects containing "type" cannot promote a snapshot to an event.
// Actual target lines are subsequently validated by encoding/json.
func fieldStart(b []byte, field string) []byte {
	depth := 0
	for i := 0; i < len(b); i++ {
		switch b[i] {
		case '{', '[':
			depth++
		case '}', ']':
			depth--
			if depth <= 0 {
				return nil
			}
		case '"':
			start := i + 1
			for i++; i < len(b) && b[i] != '"'; i++ {
				if b[i] == '\\' {
					i++
				}
			}
			if i >= len(b) {
				return nil
			}
			if depth == 1 && string(b[start:i]) == field {
				rest := bytes.TrimLeft(b[i+1:], " \r\n\t")
				if len(rest) > 0 && rest[0] == ':' {
					return bytes.TrimLeft(rest[1:], " \r\n\t")
				}
			}
		}
	}
	return nil
}

func typeName(b []byte) []byte {
	v := fieldStart(b, "type")
	if len(v) < 2 || v[0] != '"' {
		return nil
	}
	if end := bytes.IndexByte(v[1:], '"'); end >= 0 {
		return v[1 : 1+end]
	}
	return nil
}

// IsSessionMetaPrefix recognizes a top-level metadata type in the first fragment.
func IsSessionMetaPrefix(prefix []byte) bool {
	return string(typeName(prefix)) == "session_meta"
}

// IsUsageLinePrefix excludes unrelated large payloads from warnings when
// the scanner must drain a line across multiple rounds.
func IsUsageLinePrefix(b []byte) bool {
	switch lineKind(b) {
	case "session_meta", "token_count", "token_usage_record", "turn_context", "thread_settings_applied":
		return true
	}
	return false
}

func lineKind(b []byte) string {
	kind := typeName(b)
	wrapped := string(kind) == "event_msg"
	if wrapped {
		kind = typeName(fieldStart(b, "payload"))
	}
	switch string(kind) {
	case "session_meta":
		if !wrapped {
			return "session_meta"
		}
	case "token_usage_record":
		return "token_usage_record"
	case "token_count":
		return "token_count"
	case "turn_context":
		return "turn_context"
	case "thread_settings_applied":
		return "thread_settings_applied"
	case "":
		return "unknown"
	}
	return ""
}

// lineReader exposes a single line to the metadata decoder. n includes the LF.
// err describes the last ReadSlice, so a decoder stopping early can always drain
// to exactly the same boundary as the ordinary event path.
type lineReader struct {
	reader   *bufio.Reader
	part     []byte
	err      error
	n, limit int64
}

func (l *lineReader) next() {
	l.part, l.err = l.reader.ReadSlice('\n')
	l.n += int64(len(l.part))
}

func (l *lineReader) more() bool { return l.err == bufio.ErrBufferFull && l.n < l.limit }

func (l *lineReader) Read(p []byte) (int, error) {
	if len(l.part) == 0 && l.more() {
		l.next()
	}
	if len(l.part) == 0 {
		return 0, io.EOF
	}
	n := copy(p, l.part)
	l.part = l.part[n:]
	return n, nil
}

// ParseChunk starts at the caller's saved offset. Resume at BytesConsumed, not
// the reader's position (bufio may read ahead). Allow the first complete line to
// exceed a positive budget so a giant message cannot stall the cursor forever.
func ParseChunk(r io.Reader, state *CodexParserState, maxBytes, nowMs int64, filenameHint string) (ParseResult, error) {
	var result ParseResult
	br := bufio.NewReaderSize(r, BufSize)
	for result.BytesConsumed < maxBytes {
		remaining := maxBytes - result.BytesConsumed
		if state.DiscardUntilLF {
			part, err := br.ReadSlice('\n')
			if int64(len(part)) > remaining {
				result.BytesConsumed += remaining
				break
			}
			result.BytesConsumed += int64(len(part))
			switch err {
			case nil:
				state.DiscardUntilLF = false
			case bufio.ErrBufferFull:
			case io.EOF:
				result.EOFReached = true
				return result, nil
			default:
				return result, err
			}
			continue
		}
		line := lineReader{reader: br, limit: remaining}
		if result.BytesConsumed == 0 {
			line.limit = 1<<63 - 1
		}
		line.next()
		kind := lineKind(line.part)
		if state.MetaStatus == MetaUnreadable || (kind == "session_meta" && state.MetaStatus != MetaInit) {
			kind = ""
		}
		var meta SessionMeta
		var metaErr error
		var data []byte
		switch kind {
		case "", "unknown":
		case "session_meta":
			meta, metaErr = line.readMeta(filenameHint)
		default:
			if line.err == nil {
				data = line.part
			} else {
				for {
					if line.n > MaxEventLineBytes {
						break
					}
					data = append(data, line.part...)
					if !line.more() {
						break
					}
					line.next()
				}
			}
		}
		for line.more() {
			line.next()
		}
		if line.err != nil && line.err != bufio.ErrBufferFull && line.err != io.EOF {
			return result, line.err
		}
		if line.n > line.limit || line.err == bufio.ErrBufferFull {
			break
		}
		if line.err == io.EOF {
			result.EOFReached = true
			return result, nil
		}
		result.BytesConsumed += line.n
		switch kind {
		case "":
		case "unknown":
			state.UnknownFormatLines++
		case "session_meta":
			if line.n > MaxSessionMetaBytes || metaErr != nil {
				if line.n > MaxSessionMetaBytes {
					state.OversizeLines++
				} else {
					state.UnknownFormatLines++
				}
				state.MetaStatus = MetaUnreadable
				state.PendingLegacy = nil
				result.Events = nil
				continue
			}
			// A pending slot predating the first metadata has no proven owner.
			// Never attach the newly discovered creator to that slot.
			state.PendingLegacy = nil
			state.IdleLegacy, state.MatchedResponse = nil, nil
			state.PrevTotal = nil
			state.Meta = meta
			state.MetaStatus = MetaOK
			if meta.IsDerived {
				state.MetaStatus = MetaDerivedSkip
			}
		default:
			if line.n > MaxEventLineBytes {
				state.OversizeLines++
				continue
			}
			state.parseEvent(kind, data, nowMs, &result)
		}
	}
	result.BudgetExhausted = true
	return result, nil
}

// Keep the interface conversion (and heap allocation) off the non-target path.
func (l *lineReader) readMeta(filename string) (SessionMeta, error) {
	line := *l
	dec := json.NewDecoder(io.LimitReader(&line, MaxSessionMetaBytes))
	dec.UseNumber()
	var meta SessionMeta
	err := meta.readObject(dec, "root")
	if err == nil {
		if _, e := dec.Token(); e != io.EOF {
			err = errMeta
		}
	}
	thread, rollout, split := ParseFilenameIDs(filename)
	if meta.ThreadID == "" {
		meta.ThreadID = thread
	}
	meta.RolloutID = rollout
	if meta.RolloutID == "" {
		meta.RolloutID = meta.ThreadID
	}
	meta.IsDerived = split || meta.HasHistoryBase || meta.ForkedFromID != "" || meta.ParentThreadID != ""
	*l = line
	return meta, err
}

var errMeta = errors.New("usage: invalid session metadata")

// Walk only the known object paths. Never retain the instructions or tool tree.
func (m *SessionMeta) readObject(dec *json.Decoder, path string) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if tok != json.Delim('{') {
		// source can also be a simple string such as "cli".
		if path == "source" && tok != json.Delim('[') {
			return nil
		}
		if tok == nil && path != "root" && path != "payload" {
			return nil
		}
		return errMeta
	}
	payloadSeen := false
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return err
		}
		var dest *string
		switch path {
		case "root":
			if key == "payload" {
				if payloadSeen {
					return errMeta
				}
				payloadSeen = true
				if err := m.readObject(dec, "payload"); err != nil {
					return err
				}
				continue
			}
		case "payload":
			switch key {
			case "id":
				dest = &m.ThreadID
			case "creator_account_id":
				dest = &m.CreatorAccountID
			case "creator_user_id":
				dest = &m.CreatorUserID
			case "originator":
				dest = &m.Originator
			case "cli_version":
				dest = &m.CLIVersion
			case "forked_from_id":
				dest = &m.ForkedFromID
			case "source":
				if err := m.readObject(dec, "source"); err != nil {
					return err
				}
				continue
			}
		case "source":
			if key == "subagent" {
				if err := m.readObject(dec, "subagent"); err != nil {
					return err
				}
				continue
			}
		case "subagent":
			if key == "thread_spawn" {
				if err := m.readObject(dec, "thread_spawn"); err != nil {
					return err
				}
				continue
			}
		case "thread_spawn":
			if key == "parent_thread_id" {
				dest = &m.ParentThreadID
			}
		}
		if dest != nil {
			if err := dec.Decode(dest); err != nil {
				return err
			}
			continue
		}
		if (path == "root" || path == "payload") && key == "timestamp" {
			var stamp string
			if err := dec.Decode(&stamp); err != nil {
				return err
			}
			if path == "payload" || m.TimestampMs == 0 {
				m.TimestampMs = parseTime(stamp)
			}
			continue
		}
		present, err := skipValue(dec)
		if err != nil {
			return err
		}
		if key == "history_base" && (path == "payload" || path == "root") && present {
			m.HasHistoryBase = true
		}
	}
	if _, err := dec.Token(); err != nil {
		return err
	}
	if path == "root" && !payloadSeen {
		return errMeta
	}
	return nil
}

// skipValue consumes exactly one value and reports whether it was non-null.
// An iterative walk bounds stack usage even for deeply nested tool schemas.
func skipValue(dec *json.Decoder) (bool, error) {
	depth := 0
	for {
		tok, err := dec.Token()
		if err != nil {
			return false, err
		}
		switch tok {
		case json.Delim('{'), json.Delim('['):
			depth++
		case json.Delim('}'), json.Delim(']'):
			depth--
		}
		if depth == 0 {
			return tok != nil, nil
		}
	}
}

func parseTime(s string) int64 {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return 0
	}
	return t.UnixMilli()
}

type eventFields struct {
	Timestamp   string          `json:"timestamp"`
	ThreadID    string          `json:"thread_id"`
	ResponseID  string          `json:"response_id"`
	Model       *string         `json:"model"`
	ServiceTier json.RawMessage `json:"service_tier"`
	Usage       RawTokenCounts  `json:"usage"`
	Info        *struct {
		Total RawTokenCounts  `json:"total_token_usage"`
		Last  *RawTokenCounts `json:"last_token_usage"`
	} `json:"info"`
}

type eventBody struct {
	eventFields
	Type           string       `json:"type"`
	Record         *eventFields `json:"record"`
	ThreadSettings *struct {
		ThreadID    string          `json:"thread_id"`
		Model       *string         `json:"model"`
		ServiceTier json.RawMessage `json:"service_tier"`
	} `json:"thread_settings"`
}

// Missing fields inherit the thread setting. An explicit reset or an
// unsupported value must never leave a previous priority tier in force.
func eventTier(raw json.RawMessage, inherited string) string {
	if raw == nil {
		return inherited
	}
	var tier string
	if json.Unmarshal(raw, &tier) != nil {
		return ""
	}
	return NormalizeServiceTier(tier)
}

func (s *CodexParserState) parseEvent(kind string, data []byte, nowMs int64, result *ParseResult) {
	if kind == "token_count" && (s.LedgerMode == LedgerRequest || s.Meta.IsDerived || s.MetaStatus == MetaDerivedSkip) {
		return
	}
	var line struct {
		eventBody
		Payload *eventBody `json:"payload"`
	}
	if err := json.Unmarshal(data, &line); err != nil {
		s.UnknownFormatLines++
		return
	}
	body := &line.eventBody
	if line.Type == "event_msg" {
		if line.Payload == nil || line.Payload.Type != kind {
			s.UnknownFormatLines++
			return
		}
	} else if line.Type != kind {
		s.UnknownFormatLines++
		return
	}
	if line.Payload != nil {
		body = line.Payload
	}
	e := &body.eventFields
	stamp := line.Timestamp
	if e.Timestamp != "" {
		stamp = e.Timestamp
	}
	if kind == "token_usage_record" && body.Record != nil {
		e = body.Record
		if e.Timestamp != "" {
			stamp = e.Timestamp
		}
	}
	model, tier := s.CurrentModel, s.CurrentTier
	if e.Model != nil {
		model = NormalizeModel(*e.Model)
	}
	tier = eventTier(e.ServiceTier, tier)
	if kind == "turn_context" || kind == "thread_settings_applied" {
		// Forked histories can contain parent settings. Never carry those
		// onto the next response, even when the response itself is local.
		id := e.ThreadID
		if nested := body.ThreadSettings; nested != nil {
			if nested.ThreadID != "" {
				if id != "" && id != nested.ThreadID {
					return
				}
				id = nested.ThreadID
			}
			if nested.Model != nil {
				model = NormalizeModel(*nested.Model)
			}
			tier = eventTier(nested.ServiceTier, tier)
		}
		// turn_context is emitted per turn, normally without a thread ID.
		// Do not discard its model in a rollout with an underscore in its ID.
		if (kind == "thread_settings_applied" && s.Meta.IsDerived && id == "") || (id != "" && s.Meta.ThreadID != "" && id != s.Meta.ThreadID) {
			return
		}
		s.CurrentModel, s.CurrentTier = model, tier
		return
	}
	if model == "" {
		model = "unknown"
	}
	logged := parseTime(stamp)
	if kind == "token_count" {
		s.legacy(e, logged, model, tier, nowMs, result)
		return
	}
	if s.Meta.IsDerived && (e.ThreadID == "" || s.Meta.ThreadID == "") {
		return
	}
	if e.ThreadID != "" && s.Meta.ThreadID != "" && e.ThreadID != s.Meta.ThreadID {
		return
	}
	tokens, err := e.Usage.Normalize()
	if err != nil || strings.TrimSpace(e.ResponseID) == "" || logged <= 0 {
		s.AnomalyCount++
		return
	}
	if p := s.PendingLegacy; p != nil {
		// The slot was admitted only after verifying C-P == L. Consequently
		// matching its last vector also matches its verified baseline delta.
		if logged == p.LoggedMs && tokens.Equal(p.Last) {
			s.PendingLegacy = nil
		} else {
			s.emitPending(result)
		}
	}
	// Do not merge two distinct requests just because their counts match.
	// The timestamp and thread must agree at the format boundary. A replay
	// of that response must also stay suppressed after the first match.
	if s.duplicatesIdleLegacy(e.ResponseID, logged, tokens) {
		s.LedgerMode = LedgerRequest
		return
	}
	s.LedgerMode = LedgerRequest
	event := s.event()
	event.ResponseID = e.ResponseID
	if event.ThreadID == "" {
		event.ThreadID = e.ThreadID
	}
	event.LoggedMs, event.Model, event.ServiceTier = logged, model, tier
	event.Source, event.Tokens = SourceResponseRecord, tokens
	result.Events = append(result.Events, event)
}

func (s *CodexParserState) event() ParsedEvent {
	m := s.Meta
	return ParsedEvent{ThreadID: m.ThreadID, RolloutID: m.RolloutID, CreatorAccountID: m.CreatorAccountID,
		CreatorUserID: m.CreatorUserID, Originator: m.Originator, IsDerived: m.IsDerived}
}

func (s *CodexParserState) legacy(e *eventFields, logged int64, model, tier string, nowMs int64, result *ParseResult) {
	if e.Info == nil || e.Info.Last == nil {
		return
	}
	raw := e.Info.Last
	if raw.Input != nil && raw.Output != nil && *raw.Input == 0 && *raw.Output == 0 {
		return
	}
	last, err := raw.Normalize()
	total, totalErr := e.Info.Total.Normalize()
	if err != nil || totalErr != nil || logged <= 0 {
		s.AnomalyCount++
		return
	}
	s.LedgerMode = LedgerLegacy
	prev := s.PrevTotal
	if prev != nil && total.Equal(*prev) {
		return
	}
	s.PrevTotal = &total
	if prev == nil {
		if !total.Equal(last) {
			return
		}
	} else if total.Input-prev.Input != last.Input ||
		total.Output-prev.Output != last.Output ||
		total.CachedInput-prev.CachedInput != last.CachedInput ||
		total.CacheWriteInput-prev.CacheWriteInput != last.CacheWriteInput ||
		total.ReasoningOutput-prev.ReasoningOutput != last.ReasoningOutput {
		// Includes rollback: validated last counts cannot be negative.
		s.AnomalyCount++
		return
	}
	s.emitPending(result)
	s.IdleLegacy = nil
	s.PendingLegacy = &PendingLegacyEvent{ThreadID: s.Meta.ThreadID, RolloutID: s.Meta.RolloutID,
		LoggedMs: logged, Model: model, ServiceTier: tier, Total: total, Last: last, ObservedAtMs: nowMs}
}

func (s *CodexParserState) emitPending(result *ParseResult) {
	if event := FlushPending(s, 0, true); event != nil {
		result.Events = append(result.Events, *event)
	}
}

func FlushPending(state *CodexParserState, nowMs int64, force bool) *ParsedEvent {
	p := state.PendingLegacy
	if p == nil || (!force && nowMs-p.ObservedAtMs < LegacyPendingIdleMs) {
		return nil
	}
	state.PendingLegacy = nil
	if state.MetaStatus == MetaUnreadable || state.MetaStatus == MetaDerivedSkip || state.Meta.IsDerived {
		return nil
	}
	if !force {
		state.IdleLegacy = p
	}
	event := state.event()
	event.ThreadID, event.RolloutID = p.ThreadID, p.RolloutID
	event.LoggedMs, event.Model, event.ServiceTier = p.LoggedMs, p.Model, p.ServiceTier
	event.Source, event.Tokens, event.TotalTokens = SourceLegacyTokenCount, p.Last, &p.Total
	return &event
}
