package server

import (
	"context"
	"crypto/sha256"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// Serialize a device's frame handling with replacement and HTTP stop/return.
// Never hold the Hub map lock across a database operation.
func (s *Server) lockDevice(id string) func() {
	mu := &s.deviceLocks[sha256.Sum256([]byte(id))[0]]
	mu.Lock()
	return mu.Unlock
}

// tryLockDevice does not wait for a request that may take as long as OpenAI.
func (s *Server) tryLockDevice(id string) (unlock func(), ok bool) {
	mu := &s.deviceLocks[sha256.Sum256([]byte(id))[0]]
	return mu.Unlock, mu.TryLock()
}

func (s *Server) registerStream(dev store.Device, send chan hub.ServerMessage, closeCh chan hub.CloseDirective, cancel context.CancelFunc) (uint64, error) {
	defer s.lockDevice(dev.ID)()
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	if s.closing {
		return 0, store.ErrForbidden
	}
	cur, err := s.store.LookupActiveDeviceByTokenHash(dev.TokenHash)
	if err != nil || cur.ID != dev.ID {
		return 0, store.ErrForbidden
	}
	return s.hub.Register(dev.ID, send, closeCh, cancel), nil
}

// streamTime is the time of a decision. Keep the full clock resolution on
// both connections, including an explicit fraction at the start of a second.
const streamTime = "2006-01-02T15:04:05.000000000Z07:00"

type agentStream struct {
	id             uint64
	pending        store.Verdict
	interactive    bool
	allocated      bool
	budgetResumeID string
}

func (s *Server) processFrame(ctx context.Context, dev store.Device, stream *agentStream, msg hub.AgentMessage) (*hub.ServerMessage, bool) {
	defer s.lockDevice(dev.ID)()
	session := s.hub.Current(dev.ID)
	if session.ID != stream.id {
		return nil, false
	}
	fail := func() (*hub.ServerMessage, bool) {
		return &hub.ServerMessage{Type: "error", ReqID: msg.ReqID, Error: "请求与当前连接或授权不匹配"}, true
	}
	// A client takes an error for the end of its grant: it closes ChatGPT and
	// puts the own login back. A database that fails has not decided anything, so
	// the connection ends instead, and the client asks again on the next one.
	refuse := func(err error) (*hub.ServerMessage, bool) {
		if store.IsRefusal(err) {
			return fail()
		}
		if ctx.Err() == nil {
			s.errors.Record(ctx, "error", "agent_gateway", "核对授权失败: "+err.Error(), map[string]string{"deviceId": dev.ID, "tenantId": dev.TenantID})
			log.Printf("agent %s %s: %s", dev.ID, msg.Type, oauth.SanitizeError(err))
		}
		return nil, false
	}
	if msg.Type == "sync_upload" || msg.Type == "rt_upload" {
		if !validReason(msg.Reason) {
			return fail()
		}
		if msg.Type == "rt_upload" && !session.Activated {
			return fail()
		}
		if session.Activated && session.GrantID != msg.GrantID {
			return fail()
		}
		if msg.DeviceSeq != 0 && msg.DeviceSeq != session.Seq {
			d, err := s.store.DispatchState(dev.ID)
			if err != nil {
				return refuse(err)
			}
			if msg.DeviceSeq != d.Seq {
				return fail()
			}
		}
		stream.pending = store.Verdict{}
		stream.interactive = false
		return s.handleAgentMessage(ctx, dev, msg), true
	}
	if session.Stopped {
		return fail()
	}
	if (msg.Type == "ack" || msg.Type == "pull_request" || msg.Type == "heartbeat") && s.hub.Replacing(dev.ID, stream.id, msg) {
		return nil, true
	}
	if msg.Type == "ack" || msg.Type == "pull_request" {
		if !session.Activated || session.GrantID != msg.GrantID || msg.DeviceSeq != session.Seq {
			return fail()
		}
		return s.handleAgentMessage(ctx, dev, msg), true
	}
	if msg.ReqID == "" {
		return fail()
	}
	contact := store.Contact{Type: msg.Type, Intent: msg.Intent, GrantID: msg.GrantID, AccountID: msg.AccountID, Mode: msg.Mode, Seq: msg.DeviceSeq, Generation: msg.Generation, AppInfo: msg.AppInfo, ShortUntil: s.ip.shortUntil(dev.ID)}
	kind := "verify_result"
	switch msg.Type {
	case "verify":
		if msg.BudgetResumeID != "" && (msg.Intent != "interactive" || !msg.BudgetCapable || !s.store.CanResumeBudget(dev.TenantID, dev.ID, msg.BudgetResumeID)) {
			return fail()
		}
		stream.budgetResumeID = msg.BudgetResumeID
		if err := s.store.BudgetCapability(dev.ID, msg.BudgetCapable); err != nil {
			return refuse(err)
		}
		if msg.Intent == "replace" {
			if !s.hub.TakeChange(dev.ID, dev.TenantID, stream.id, msg) {
				return fail()
			}
			contact.Intent = "resume"
		} else if msg.Intent != "resume" && msg.Intent != "interactive" {
			return fail()
		}
		s.hub.Deactivate(dev.ID, stream.id)
		if msg.AcceptChanges {
			s.hub.EnableChanges(dev.ID, stream.id)
		}
		stream.pending = store.Verdict{}
		stream.interactive = false
	case "allocate":
		if stream.budgetResumeID != msg.BudgetResumeID || msg.BudgetResumeID != "" && !s.store.CanResumeBudget(dev.TenantID, dev.ID, msg.BudgetResumeID) {
			return fail()
		}
		if !stream.interactive || stream.allocated || session.Activated {
			return fail()
		}
		stream.allocated = true
		stream.interactive = false
		seq := stream.pending.Seq
		stream.pending = store.Verdict{}
		if err := s.coord.Allocate(ctx, dev.ID, stream.id, seq, msg.GrantID); err != nil {
			return fail()
		}
		contact = store.Contact{Type: "verify", Intent: "interactive", GrantID: msg.GrantID}
	case "activate":
		p := stream.pending
		stream.pending = store.Verdict{}
		stream.interactive = false
		if session.Activated || p.Decision != "active" || p.GrantID != msg.GrantID || p.Seq != msg.DeviceSeq || p.Mode != msg.Mode || p.Mode == store.GrantLease && p.Generation != msg.Generation {
			return fail()
		}
		kind = "activated"
	case "heartbeat":
		if !session.Activated || session.GrantID != msg.GrantID || session.Seq != msg.DeviceSeq {
			if s.hub.Replacing(dev.ID, stream.id, msg) {
				return nil, true
			}
			s.hub.Retire(dev.ID, session)
			return fail()
		}
		kind = "heartbeat_ack"
	default:
		return fail()
	}
	v, err := s.store.CheckContact(dev.ID, contact)
	if err != nil {
		s.hub.Deactivate(dev.ID, stream.id)
		return refuse(err)
	}
	if s.ip.confirms(dev.ID, stream.id, v) {
		// The end of the pause may just have missed that.
		if held, err := s.store.IPHoldsOf(dev.ID); err == nil && len(held) == 0 {
			if v, err = s.store.CheckContact(dev.ID, contact); err != nil {
				s.hub.Deactivate(dev.ID, stream.id)
				return refuse(err)
			}
			s.ip.confirms(dev.ID, stream.id, v)
		}
	}
	if v.IPShort && kind != "heartbeat_ack" && time.Unix(v.VerifyBy, 0).Sub(v.ServerTime) < ipShortLeast {
		return nil, false
	}
	if stream.budgetResumeID != "" && v.Decision == "active" && (v.Mode != store.GrantShare || !s.store.CanResumeBudget(dev.TenantID, dev.ID, stream.budgetResumeID)) {
		return fail()
	}
	verifyBy := store.FormatTime(v.VerifyBy)
	reply := hub.ServerMessage{VerifyBy: &verifyBy, Type: kind, ReqID: msg.ReqID, Decision: v.Decision, DeviceID: dev.ID, TenantID: dev.TenantID, GrantID: v.GrantID, AccountID: v.AccountID, Mode: v.Mode, DeviceSeq: v.Seq, Generation: v.Generation, ServerTime: v.ServerTime.UTC().Format(streamTime), EndsAt: store.FormatTime(v.EndsAt), Moved: v.Decision == "none" && v.Moved}
	if v.Decision == "active" {
		reply.GraceSeconds = s.graceFor(dev, v)
	}
	switch kind {
	case "verify_result":
		if msg.Intent == "replace" && (v.Decision != "active" || v.Seq != msg.DeviceSeq || v.GrantID != msg.GrantID || v.AccountID != msg.AccountID || v.Mode != msg.Mode) {
			return fail()
		}
		stream.interactive = msg.Type == "verify" && msg.Intent == "interactive" && v.Decision != "returning"
		if msg.Type != "allocate" && v.Mode == store.GrantLease && msg.Generation != v.Generation {
			// The client must reconcile generations and verify again.
			v.Decision = "none"
		}
		stream.pending = v
	case "activated":
		if v.Decision != "active" {
			reply.Type = "verify_result"
			return &reply, true
		}
		reply.ConnID = stream.id
		if !s.hub.Activate(dev.ID, stream.id, reply) {
			return nil, false
		}
		stream.budgetResumeID = ""
		s.coord.PushCurrentStateToDevice(dev.ID)
		return nil, true
	case "heartbeat_ack":
		reply.ConnID = stream.id
		if v.Decision != "active" {
			// A renewal can race an in-flight heartbeat before the scheduler
			// queues the notification. Only reconcile the exact same live grant.
			if v.Seq > session.Seq && v.GrantID == session.GrantID && v.Decision == "none" {
				g, valid, e := s.store.CheckActiveGrantValid(dev.ID)
				if e == nil && valid && g.ID == session.GrantID && g.AccountID == v.AccountID && s.hub.OfferChange(session, session.GrantID, *g) {
					return nil, true
				}
			}
			if s.hub.Replacing(dev.ID, stream.id, msg) {
				return nil, true
			}
			s.hub.Retire(dev.ID, session)
		}
	}
	return &reply, true
}

// graceFor returns for how many seconds a computer may go on without contact.
// Clients take two minutes at least and a day at most. A computer that sleeps,
// changes its network or updates its client loses contact for longer than that,
// and then has to close ChatGPT although its grant is as good as before.
//
// This only covers silence. EndsAt still ends a confirmation on time, also for a
// usage check and a paused address, and whatever changes while the computer is
// connected takes effect at once.
func (s *Server) graceFor(dev store.Device, v store.Verdict) int64 {
	switch {
	case v.IPPaused:
		return 0
	case v.OwnLogin:
		return ownLoginGrace
	case v.Mode != store.GrantShare || v.Rental:
		// Whoever gets the account next expects to have it alone, and it is free
		// again as soon as the grant is revoked, not when this computer hears it.
		return 0
	}
	grace := int64(s.contactGrace / time.Second)
	if left, limited := s.updateLeft(dev); limited {
		// Silence must not carry an outdated client beyond its time.
		grace = min(grace, left)
	}
	return max(0, grace)
}

func validReason(reason string) bool {
	return reason == "" || reason == "stop" || reason == "user_return"
}

func (s *Server) handleStop(w http.ResponseWriter, r *http.Request) {
	dev, ok := s.requireDevice(w, r)
	if !ok {
		return
	}
	defer s.lockDevice(dev.ID)()
	if err := s.store.StopDispatch(dev.ID); err != nil {
		writeStoreErr(w, err)
		return
	}
	s.hub.Stop(dev.ID)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) syncStop(id string) {
	if d, err := s.store.DispatchState(id); err == nil && !d.Enabled {
		s.hub.Stop(id)
	}
}

func (s *Server) handleReceipt(w http.ResponseWriter, r *http.Request) {
	dev, ok := s.requireDevice(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	gid := q.Get("grantId")
	var gen int64
	var err error
	if q.Has("generation") {
		gen, err = strconv.ParseInt(q.Get("generation"), 10, 64)
	}
	if gid == "" || err != nil || gen < 0 {
		writeStoreErr(w, store.ErrInvalid)
		return
	}
	receipt, err := s.store.LeaseReturnReceipt(dev.ID, gid, gen)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, receipt)
}
