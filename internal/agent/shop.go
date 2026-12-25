package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/bits"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// The shop of the desktop windows. Prices, balances and orders come from the
// server and go to the window that asked, they are not kept here. What is kept,
// in a file, is a request whose answer has not arrived: before the user buys
// anything else, the server says what became of it. See docs/shop/client.md.

const (
	shopFileName = "shop-request.json"
	shopWait     = 15 * time.Second
	shopCodeWait = 25 * time.Second // the server asks the payment provider first
)

// ShopReply is what a window gets. A refusal is not an error of the call: the
// window acts on its code.
type ShopReply struct {
	*shopPage
	Order   json.RawMessage `json:"order,omitempty"`
	Payment *ShopPayment    `json:"payment,omitempty"`
	Error   *ShopError      `json:"error,omitempty"`
	// Checking: a request is out and nobody knows yet what came of it. That is
	// found out by shop_get and nowhere else. Then Order is what it bought, a
	// payment is Pending or among the Results, and Ended says that nothing came
	// of it.
	Checking  bool `json:"checking,omitempty"`
	Ended     bool `json:"ended,omitempty"`
	TopupOnly bool `json:"topupOnly,omitempty"` // checking or ending a top-up, not a purchase
	// A top-up has ended, but an earlier one that was made here may have been paid,
	// so nothing can be said about money. Again: it was for another code in the
	// place of that one.
	Others bool `json:"others,omitempty"`
	Again  bool `json:"again,omitempty"`
	// Confirmed: the password need not be entered for a purchase now.
	Confirmed bool `json:"confirmed"`
}

type ShopError struct {
	Code string `json:"code,omitempty"`
	Text string `json:"text"`
}

// shopPage passes on what GET /agent/v1/shop says.
type shopPage struct {
	Products json.RawMessage `json:"products,omitempty"`
	Balance  int64           `json:"balance"`
	// LastOrder goes back with a purchase, see store.SeenShop.
	LastOrder string          `json:"lastOrder"`
	Paused    bool            `json:"paused"`
	CanTopup  bool            `json:"canTopup"`
	TopupMin  int64           `json:"topupMin"`
	TopupMax  int64           `json:"topupMax"`
	Codes     bool            `json:"codes"` // top up by scanning, see ShopPayment.Code
	Orders    json.RawMessage `json:"orders,omitempty"`
	// Payments of the server are not for the window. Pending says that there is
	// an unpaid one made here, so that the window looks again. Results are those
	// made here whose money has come while nobody looked.
	Payments []ShopPayment `json:"payments,omitempty"`
	Pending  bool          `json:"pending,omitempty"`
	Results  []ShopPayment `json:"results,omitempty"`
}

// ShopPayment tops up the balance. Its page is opened by the shell, see shopLink,
// so that no window ever holds the address.
type ShopPayment struct {
	No        string `json:"no"`
	Amount    int64  `json:"amount"`
	Status    string `json:"status"`
	ExpiresAt string `json:"expiresAt"`
	Path      string `json:"path,omitempty"`
	// ByCode: it is scanned and has no page. The window needs to know that also
	// when the code is not there any more.
	ByCode bool `json:"byCode,omitempty"`
	// Code is what the window draws as a QR code, for CodeSeconds from now. It is
	// only in the answer to the request for it, and is neither kept nor logged.
	Code        string `json:"code,omitempty"`
	CodeSeconds int    `json:"codeSeconds,omitempty"`
}

// shopAsk is a request as it is sent: a top-up, or a purchase from the balance.
// It holds neither password nor proof.
type shopAsk struct {
	Idem   string   `json:"idem"`
	Amount int64    `json:"amount,omitempty"`
	Buy    *shopBuy `json:"buy,omitempty"`
	// Way is "code" if the server offers that, otherwise it would refuse this.
	// Instead is the payment whose code has run out.
	Way     string `json:"way,omitempty"`
	Instead string `json:"instead,omitempty"`
}

type shopBuy struct {
	ProductID string          `json:"productId"`
	ParentID  string          `json:"parentId,omitempty"`
	Price     int64           `json:"price"`
	Seen      *store.SeenShop `json:"seen"`
}

// shopNote belongs to one user on one server.
type shopNote struct {
	Ask *shopAsk `json:"ask,omitempty"`
	// Watch are payments made here, until the user has heard of their money. One
	// that ran out stays, it may still be paid. The server names what came of it
	// for a day.
	Watch []string `json:"watch,omitempty"`
}

type shopState struct {
	mu    sync.Mutex // held during a request that buys or settles
	proof struct {   // guarded by Core.mu with identityGen
		text  string
		until time.Time
		gen   uint64
	}
}

// shopUser is who asks, for one call.
type shopUser struct {
	server, key string
	gen         uint64
	hc          *http.Client
}

func (c *Core) shopUser() (u shopUser, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.isEnrolledLocked() {
		return u, errors.New("请先登录")
	}
	if u.hc, _, err = c.buildClientLocked(); err != nil {
		return u, err
	}
	u.server, u.gen = strings.TrimRight(c.cfg.ServerURL, "/"), c.identityGen
	u.key = store.HashSHA256(u.server + "|" + c.cfg.TenantID)[:32]
	return u, nil
}

// ---------- the file ----------

func (c *Core) shopPath() string { return filepath.Join(c.stateDir, shopFileName) }

func (c *Core) shopNotes() (map[string]shopNote, error) {
	raw, err := readOptionalFile(c.shopPath())
	if err != nil {
		return nil, err
	}
	notes := map[string]shopNote{}
	if raw != nil && json.Unmarshal(raw, &notes) != nil {
		// It is replaced as a whole, so this is not half a file. Whatever it was,
		// nothing can be done with it.
		log.Printf("商店请求记录无法读取，已重新开始")
		return map[string]shopNote{}, nil
	}
	return notes, nil
}

// changeShopNote is called with shop.mu held.
func (c *Core) changeShopNote(key string, change func(*shopNote)) error {
	notes, err := c.shopNotes()
	if err != nil {
		return err
	}
	n := notes[key]
	change(&n)
	if n.Watch = slices.Compact(n.Watch); len(n.Watch) > 100 {
		n.Watch = n.Watch[len(n.Watch)-100:]
	}
	if notes[key] = n; n.Ask == nil && len(n.Watch) == 0 {
		delete(notes, key)
	}
	raw, err := json.Marshal(notes)
	if err != nil {
		return err
	}
	return atomicWriteFile(c.shopPath(), raw, 0600)
}

func (n *shopNote) unwatch(no string) {
	n.Watch = slices.DeleteFunc(n.Watch, func(x string) bool { return x == no })
}

func (n *shopNote) watch(no string) {
	n.unwatch(no)
	n.Watch = append(n.Watch, no)
}

// ---------- the server ----------

// errShopUnknown means that a request may or may not have been carried out.
var errShopUnknown = errors.New("网络连接失败，请稍后重试")

// shopCall returns a *refusal for a clear no and errShopUnknown for everything
// that leaves the outcome open.
func (c *Core) shopCall(ctx context.Context, u shopUser, verb, path string, body, out any) error {
	wait := shopWait
	if ask, ok := body.(shopAsk); ok && ask.Way != "" {
		wait = shopCodeWait
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	var raw io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		raw = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, verb, u.server+"/agent/v1/shop"+path, raw)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	announce(req)
	res, err := u.hc.Do(req)
	if err != nil {
		return errShopUnknown
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 2<<20))
	if err != nil {
		return errShopUnknown
	}
	if res.StatusCode == http.StatusOK {
		if out != nil && json.Unmarshal(data, out) != nil {
			return errShopUnknown
		}
		return nil
	}
	if res.StatusCode >= 500 || res.StatusCode == http.StatusRequestTimeout || res.StatusCode < 400 {
		return errShopUnknown
	}
	c.triggerGrantsRefresh()
	var reply struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	_ = json.Unmarshal(data, &reply)
	no := &refusal{status: res.StatusCode, code: reply.Code, text: UserErrorText(reply.Error)}
	switch {
	case no.status == http.StatusUnauthorized:
		no.code, no.text = "login_required", "登录已失效，请重新登录"
	case no.status == http.StatusNotFound && no.code == "" && reply.Error == "":
		no.code, no.text = "unsupported", "服务器暂不支持在客户端购买，请到网站购买"
	case no.text == "":
		no.text = "操作未完成，请稍后重试"
	}
	return no
}

func shopRefused(err error) *ShopError {
	var no *refusal
	if errors.As(err, &no) {
		return &ShopError{Code: no.code, Text: no.text}
	}
	return &ShopError{Text: UserErrorText(err.Error())}
}

type shopAnswer struct {
	Order   json.RawMessage `json:"order"`
	Payment *ShopPayment    `json:"payment"`
	Ended   bool            `json:"ended"`
}

// ---------- calls of the windows ----------

func (c *Core) shopDispatch(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	u, err := c.shopUser()
	if err != nil {
		return nil, err
	}
	defer u.hc.CloseIdleConnections()
	return c.shopRequest(ctx, u, method, raw)
}

func (c *Core) shopRequest(ctx context.Context, u shopUser, method string, raw json.RawMessage) (any, error) {
	// The Mac window waits 35 seconds for the whole operation, including
	// confirmation, retries and any follow-up reads.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	switch method {
	case "shop_get":
		return c.shopGet(ctx, u)
	case "shop_buy":
		return c.shopBuy(ctx, u, raw)
	}
	var p struct {
		No    string `json:"no"`
		Check bool   `json:"check"`
	}
	if json.Unmarshal(raw, &p) != nil || !paymentNo.MatchString(p.No) {
		return nil, errors.New("付款单号无效")
	}
	switch method {
	case "shop_payment":
		return c.shopPayment(ctx, u, p.No, p.Check)
	case "shop_seen":
		c.shop.mu.Lock()
		defer c.shop.mu.Unlock()
		err := c.changeShopNote(u.key, func(n *shopNote) { n.unwatch(p.No) })
		return map[string]bool{"ok": err == nil}, err
	case "shop_payment_link":
		return c.shopLink(ctx, u, p.No)
	}
	return nil, errors.New("未知操作")
}

var paymentNo = regexp.MustCompile(`^[0-9]{10,32}$`)

func (c *Core) reply(r *ShopReply) *ShopReply {
	proof, _ := c.shopProof()
	r.Confirmed = proof != ""
	if r.Payment != nil {
		r.Payment.Path = ""
	}
	return r
}

func (c *Core) shopGet(ctx context.Context, u shopUser) (*ShopReply, error) {
	c.shop.mu.Lock()
	defer c.shop.mu.Unlock()
	out, err := c.settleShop(ctx, u)
	if err != nil {
		return nil, err
	}
	page := &shopPage{}
	if err := c.shopCall(ctx, u, http.MethodGet, "", nil, page); err != nil {
		// Never an older page, what is on it may have been paid since.
		out.Error = shopRefused(err)
		return c.reply(out), nil
	}
	notes, err := c.shopNotes()
	if err != nil {
		return nil, err
	}
	for _, p := range page.Payments {
		if !slices.Contains(notes[u.key].Watch, p.No) {
			continue
		}
		if p.Path = ""; p.Status == "pending" {
			page.Pending = true
		} else if p.Status == "paid" {
			page.Results = append(page.Results, p)
		}
	}
	page.Payments = nil
	out.shopPage = page
	return c.reply(out), nil
}

// settleShop finds out what became of a request without an answer, if there is
// one. While the server cannot be reached, nobody knows.
func (c *Core) settleShop(ctx context.Context, u shopUser) (*ShopReply, error) {
	notes, err := c.shopNotes()
	if err != nil {
		return nil, err
	}
	ask := notes[u.key].Ask
	if ask == nil {
		return &ShopReply{}, nil
	}
	var got shopAnswer
	err = c.shopCall(ctx, u, http.MethodPost, "/requests/"+ask.Idem+"/close", struct{}{}, &got)
	if err == nil && !got.Ended && got.Order == nil && got.Payment == nil {
		err = errShopUnknown
	}
	if err != nil {
		return &ShopReply{Checking: true, TopupOnly: ask.Buy == nil, Error: shopRefused(err)}, nil
	}
	if err = c.shopAnswered(u, got); err != nil {
		return nil, err
	}
	topup := got.Ended && ask.Buy == nil
	return &ShopReply{Order: got.Order, Ended: got.Ended, TopupOnly: topup, Others: topup && len(notes[u.key].Watch) > 0, Again: topup && ask.Instead != ""}, nil
}

// shopAnswered goes from waiting for an answer to watching the payment, if it
// was one, in a single write.
func (c *Core) shopAnswered(u shopUser, got shopAnswer) error {
	if got.Order != nil {
		c.triggerGrantsRefresh() // a new account may be there
	}
	return c.changeShopNote(u.key, func(n *shopNote) {
		n.Ask = nil
		if got.Payment != nil {
			n.watch(got.Payment.No)
		}
	})
}

func (c *Core) shopBuy(ctx context.Context, u shopUser, raw json.RawMessage) (*ShopReply, error) {
	var p struct {
		shopAsk
		Password string `json:"password"`
	}
	if json.Unmarshal(raw, &p) != nil || p.Amount < 0 || (p.Amount > 0) == (p.Buy != nil) || p.Buy != nil && p.Buy.Seen == nil {
		return nil, errors.New("请重新选择商品")
	}
	// A second click while the first is under way.
	if !c.shop.mu.TryLock() {
		return nil, errors.New("上一次操作还没有完成，请稍候")
	}
	defer c.shop.mu.Unlock()
	notes, err := c.shopNotes()
	if err != nil {
		return nil, err
	}
	if before := notes[u.key].Ask; before != nil {
		// Nothing new before it is clear what happened last time.
		return c.reply(&ShopReply{Checking: true, TopupOnly: before.Buy == nil}), nil
	}
	if p.Password != "" {
		var ok struct {
			Proof   string `json:"proof"`
			Seconds int    `json:"seconds"`
		}
		if err := c.shopCall(ctx, u, http.MethodPost, "/confirm", map[string]string{"password": p.Password}, &ok); err != nil {
			return c.reply(&ShopReply{Error: shopRefused(err)}), nil
		}
		c.keepProof(ok.Proof, time.Duration(ok.Seconds)*time.Second, u.gen)
	}
	proof, gen := c.shopProof()
	if gen != u.gen {
		return nil, errors.New("登录已变更，请重新选择商品")
	}
	ask := p.shopAsk
	ask.Idem = newRequestID()
	if err := c.changeShopNote(u.key, func(n *shopNote) { n.Ask = &ask }); err != nil {
		return nil, fmt.Errorf("无法保存购买记录: %w", err)
	}
	path, body := "/topups", any(ask)
	if ask.Buy != nil {
		path, body = "/orders", struct {
			shopBuy
			Idem  string `json:"idem"`
			Proof string `json:"proof,omitempty"`
		}{*ask.Buy, ask.Idem, proof}
	}
	var got shopAnswer
	err = c.shopCall(ctx, u, http.MethodPost, path, body, &got)
	if err == nil && got.Order == nil && got.Payment == nil {
		err = errShopUnknown
	}
	var no *refusal
	switch {
	case err == nil:
		if err = c.shopAnswered(u, got); err != nil {
			log.Printf("保存购买结果失败，下次打开商店时重新核对: %s", localError(err))
		}
		return c.reply(&ShopReply{Order: got.Order, Payment: got.Payment}), nil
	case errors.As(err, &no) && no.status != http.StatusUnauthorized:
		if no.code == "confirm_required" {
			c.keepProof("", 0, u.gen)
		}
		if err := c.changeShopNote(u.key, func(n *shopNote) { n.Ask = nil }); err != nil {
			return nil, err
		}
		return c.reply(&ShopReply{Error: shopRefused(no)}), nil
	}
	return c.reply(&ShopReply{Checking: true, TopupOnly: ask.Buy == nil}), nil
}

func (c *Core) shopPayment(ctx context.Context, u shopUser, no string, check bool) (*ShopReply, error) {
	var p ShopPayment
	verb, path := http.MethodGet, "/topups/"+no
	if check {
		verb, path = http.MethodPost, path+"/check"
	}
	if err := c.shopCall(ctx, u, verb, path, nil, &p); err != nil {
		return c.reply(&ShopReply{Error: shopRefused(err)}), nil
	}
	if p.No != no {
		return nil, errors.New("服务器响应无效，请稍后重试")
	}
	return c.reply(&ShopReply{Payment: &p}), nil
}

// shopLink is the address of a payment page, for the shell alone. It is asked for
// at the moment it is opened, so it never belongs to an earlier payment.
func (c *Core) shopLink(ctx context.Context, u shopUser, no string) (any, error) {
	var p ShopPayment
	if err := c.shopCall(ctx, u, http.MethodGet, "/topups/"+no, nil, &p); err != nil {
		return nil, errors.New(shopRefused(err).Text)
	}
	if p.No != no || p.Path == "" {
		return nil, errors.New("这笔付款已结束，请刷新后查看")
	}
	link, err := url.Parse(p.Path)
	if err != nil || link.IsAbs() || link.Host != "" || link.Path != "/pay/"+no {
		return nil, errors.New("付款链接无效，请重新发起")
	}
	return map[string]string{"url": u.server + p.Path}, nil
}

// ---------- the password was confirmed ----------

func (c *Core) keepProof(text string, lasts time.Duration, gen uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if gen != c.identityGen {
		return // The answer belongs to an earlier login.
	}
	p := &c.shop.proof
	// A little less, so that it does not run out on the way.
	p.text, p.until, p.gen = text, time.Now().Add(lasts-15*time.Second), gen
}

func (c *Core) shopProof() (string, uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := &c.shop.proof
	if p.gen != c.identityGen || !time.Now().Before(p.until) {
		return "", c.identityGen
	}
	return p.text, c.identityGen
}

// ---------- signing in and up ----------

// canRegister asks whether the server takes registrations from here. Whatever
// goes wrong, the login window then just does not offer it.
func (c *Core) canRegister(ctx context.Context) bool {
	c.mu.Lock()
	server, ca, sure := strings.TrimRight(c.cfg.ServerURL, "/"), c.cfg.CAPath, !c.unconfirmedServer && !c.isEnrolledLocked()
	c.mu.Unlock()
	if !sure || server == "" {
		return false
	}
	hc, err := NewBearerClient("", ca)
	if err != nil {
		return false
	}
	defer hc.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server+"/agent/v1/register", nil)
	if err != nil {
		return false
	}
	announce(req)
	res, err := hc.Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	var got struct {
		Open bool `json:"open"`
	}
	return res.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(res.Body, 4<<10)).Decode(&got) == nil && got.Open
}

func newRequestID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// computerLogin is the answer to a sign-in and to a registration.
type computerLogin struct {
	TenantID   string `json:"tenantId"`
	DeviceID   string `json:"deviceId"`
	TenantName string `json:"tenantName"`
	Token      string `json:"token"`
	Proof      string `json:"proof"`
}

// proofLasts is how long the proof that comes with a login is good for.
const proofLasts = 10 * time.Minute

// lostAnswer is a transport error after which nobody knows whether the server
// has done what it was asked for.
type lostAnswer struct{ error }

func (e lostAnswer) Unwrap() error { return e.error }

func (c *Core) registrationPath() string {
	return filepath.Join(c.stateDir, "registration-request.json")
}

// Keep only a request number and which sign-up it belongs to. The server
// checks the password again and decides whether the request can be resumed.
// Core.opMu serializes registration and the subsequent login write.
func (c *Core) registrationID(server, username string) (string, error) {
	path := c.registrationPath()
	raw, err := readOptionalFile(path)
	if err != nil {
		return "", err
	}
	var note struct{ Key, Idem string }
	key := store.HashSHA256(server + "|" + strings.ToLower(username))
	if json.Unmarshal(raw, &note) == nil && note.Key == key && len(note.Idem) == 32 {
		return note.Idem, nil
	}
	note.Key, note.Idem = key, newRequestID()
	raw, err = json.Marshal(note)
	if err != nil {
		return "", err
	}
	return note.Idem, atomicWriteFile(path, raw, 0600)
}

// signUpComputer registers and signs in. The same number goes with every try
// until there is an answer, also if the user starts it again: otherwise the name
// would be taken, by themselves.
func (c *Core) signUpComputer(ctx context.Context, server string, hc *http.Client, username, password, invite, name string, homes []string) (computerLogin, error) {
	idem, err := c.registrationID(server, username)
	if err != nil {
		return computerLogin{}, err
	}
	in := describeComputer(username, password, name, homes)
	in["invite"], in["idem"] = inviteCode(invite), idem
	for try := 0; ; try++ {
		rctx, cancel := context.WithTimeout(ctx, shopWait)
		out, err := postComputer(rctx, server, hc, "/agent/v1/register", in)
		cancel()
		var lost lostAnswer
		if errors.As(err, &lost) && try < 1 && ctx.Err() == nil {
			continue
		}
		return out, err
	}
}

// inviteCode accepts a whole invitation link as well.
func inviteCode(text string) string {
	text = strings.TrimSpace(text)
	if u, err := url.Parse(text); err == nil && u.Fragment != "" {
		if q, err := url.ParseQuery(u.Fragment); err == nil && q.Get("invite") != "" {
			return strings.TrimSpace(q.Get("invite"))
		}
	}
	return text
}

// solvePuzzle does what the website does in the browser, see puzzles in
// internal/server. It takes a fraction of a second.
func solvePuzzle(ctx context.Context, token string, want int) (string, bool) {
	if token == "" || want < 1 || want > 24 {
		return "", false
	}
	for n := 0; ; n++ {
		if n%4096 == 0 && ctx.Err() != nil {
			return "", false
		}
		answer := strconv.Itoa(n)
		sum := sha256.Sum256([]byte(token + ":" + answer))
		if bits.LeadingZeros32(uint32(sum[0])<<24|uint32(sum[1])<<16|uint32(sum[2])<<8|uint32(sum[3])) >= want {
			return answer, true
		}
	}
}
