package server

import (
	"context"
	"crypto/sha256"
	"net/http"
	"strconv"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// Serialize a device's frame handling with replacement and HTTP stop/return.
// Never hold the Hub map lock across a database operation.
func (s *Server) lockDevice(id string) func() {
	mu := &s.deviceLocks[sha256.Sum256([]byte(id))[0]]
	mu.Lock()
	return mu.Unlock
}

func (s *Server) registerStream(dev store.Device, protocol int, send chan hub.ServerMessage, closeCh chan hub.CloseDirective, cancel context.CancelFunc) (uint64, error) {
	defer s.lockDevice(dev.ID)()
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	if s.closing {
		return 0, store.ErrForbidden
	}
	var cur store.Device
	var err error
	if dev.TokenHash != "" {
		cur, err = s.store.LookupActiveDeviceByTokenHash(dev.TokenHash)
	} else {
		cur, err = s.store.LookupActiveDeviceByCert(dev.CertFingerprint)
	}
	if err != nil || cur.ID != dev.ID {
		return 0, store.ErrForbidden
	}
	if protocol == 2 {
		err = s.store.UseProtocolV2(dev.ID)
	} else {
		err = s.store.TouchDeviceHeartbeat(dev.ID, nil)
	}
	if err != nil {
		return 0, err
	}
	return s.hub.RegisterSession(dev.ID, protocol, send, closeCh, cancel), nil
}

type agentStream struct {
	id             uint64
	protocol       int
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
	switch msg.Type {
	case "stop":
		if err := s.store.StopDispatch(dev.ID); err != nil {
			return fail()
		}
		s.hub.Stop(dev.ID)
		return &hub.ServerMessage{Type: "stopped", ReqID: msg.ReqID, OK: true}, true
	case "return_upload", "return_ack", "sync_upload", "rt_upload":
		if !validReason(msg.Reason) {
			return fail()
		}
		if stream.protocol == 2 {
			if msg.Type == "rt_upload" && !session.Activated {
				return fail()
			}
			if session.Activated && session.GrantID != msg.GrantID {
				return fail()
			}
			if msg.DeviceSeq != 0 && msg.DeviceSeq != session.Seq {
				d, err := s.store.DispatchState(dev.ID)
				if err != nil || msg.DeviceSeq != d.Seq {
					return fail()
				}
			}
			stream.pending = store.Verdict{}
			stream.interactive = false
		}
		return s.handleAgentMessage(ctx, dev, msg), true
	}
	if session.Stopped {
		return fail()
	}
	if stream.protocol == 1 {
		return s.handleAgentMessage(ctx, dev, msg), true
	}
	if (msg.Type == "ack" || msg.Type == "pull_request" || msg.Type == "heartbeat") && s.hub.Replacing(dev.ID, stream.id, msg) {
		return nil, true
	}
	if msg.Type == "ack" || msg.Type == "pull_request" || msg.Type == "wipe_ack" {
		if !session.Activated || session.GrantID != msg.GrantID || msg.DeviceSeq != session.Seq {
			return fail()
		}
		return s.handleAgentMessage(ctx, dev, msg), true
	}
	if msg.ReqID == "" {
		return fail()
	}
	contact := store.Contact{Type: msg.Type, Intent: msg.Intent, GrantID: msg.GrantID, AccountID: msg.AccountID, Mode: msg.Mode, Seq: msg.DeviceSeq, Generation: msg.Generation, AppInfo: msg.AppInfo}
	kind := "verify_result"
	switch msg.Type {
	case "verify":
		if msg.BudgetResumeID != "" && (msg.Intent != "interactive" || !msg.BudgetCapable || !s.store.CanResumeBudget(dev.TenantID, dev.ID, msg.BudgetResumeID)) {
			return fail()
		}
		stream.budgetResumeID = msg.BudgetResumeID
		if err := s.store.BudgetCapability(dev.ID, msg.BudgetCapable); err != nil {
			return fail()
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
		return fail()
	}
	if stream.budgetResumeID != "" && v.Decision == "active" && (v.Mode != store.GrantShare || !s.store.CanResumeBudget(dev.TenantID, dev.ID, stream.budgetResumeID)) {
		return fail()
	}
	verifyBy := store.FormatTime(v.VerifyBy)
	reply := hub.ServerMessage{VerifyBy: &verifyBy, Type: kind, ReqID: msg.ReqID, Decision: v.Decision, DeviceID: dev.ID, TenantID: dev.TenantID, GrantID: v.GrantID, AccountID: v.AccountID, Mode: v.Mode, DeviceSeq: v.Seq, Generation: v.Generation, ServerTime: store.FormatTime(v.ServerTime), EndsAt: store.FormatTime(v.EndsAt)}
	if v.OwnLogin {
		reply.GraceSeconds = ownLoginGrace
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

func validReason(reason string) bool {
	return reason == "" || reason == "stop" || reason == "user_return"
}

func (s *Server) confirmReturn(dev store.Device, msg hub.AgentMessage) *hub.ServerMessage {
	gen := msg.Generation
	var err error
	if hasBundle(msg) {
		gen, err = s.stageReturn(dev, msg)
	}
	if err == nil {
		err = s.store.ConfirmLeaseReturnWipe(msg.GrantID, msg.AccountID, dev.ID, gen, msg.Wiped, msg.Reason)
	}
	if err != nil && msg.Wiped && s.returnAlreadyConfirmed(dev.ID, msg) {
		return &hub.ServerMessage{Type: "return_confirmed", ReqID: msg.ReqID, GrantID: msg.GrantID, AccountID: msg.AccountID, Generation: msg.Generation, OK: true}
	}
	reply := &hub.ServerMessage{Type: "return_confirmed", ReqID: msg.ReqID, GrantID: msg.GrantID, AccountID: msg.AccountID, Generation: gen, OK: err == nil}
	if err != nil {
		if msg.Reason == "stop" {
			s.syncStop(dev.ID)
		}
		_, reply.Error = storeErrorResponse(err)
	} else if msg.Reason == "stop" {
		s.syncStop(dev.ID)
	} else {
		s.afterLeaseReturn(dev.ID, msg.GrantID, msg.AccountID)
	}
	return reply
}

func (s *Server) returnAlreadyConfirmed(id string, msg hub.AgentMessage) bool {
	if msg.Generation <= 0 {
		return false
	}
	r, err := s.store.LeaseReturnReceipt(id, msg.GrantID, msg.Generation)
	if err != nil || r.Status != "returned" || r.FinalGeneration != msg.Generation {
		return false
	}
	closed, err := s.store.IsGrantClosedForDevice(msg.GrantID, msg.AccountID, id)
	return err == nil && closed
}

func (s *Server) handleStop(w http.ResponseWriter, r *http.Request) {
	dev, _, ok := s.requireDevice(w, r)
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
	dev, _, ok := s.requireDevice(w, r)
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
