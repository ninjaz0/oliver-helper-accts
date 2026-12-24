package main

import (
	"runtime"

	"time"
	"unsafe"

	"github.com/ninjaz0/oliver-helper-accts/internal/signin"
	"golang.org/x/sys/windows"
)

// signinCover lies over the page in the same window, as a child window above
// that of WebView2. Chromium only looks at the outer windows to tell whether a
// page can be seen, so for the page nothing changes. When there is something to
// do on the page, the cover shrinks to a bar above it.
type signinCover struct {
	main, plate          uintptr
	title, detail, note  uintptr // texts
	buttons              map[string]uintptr
	send                 func(event string)
	dpi                  uint32
	colours              coverColours
	brush, barBrush      uintptr
	bold, plain, strong  uintptr // fonts
	status               coverState
	text                 coverSays
	still                bool // the person wants no motion
	shown                bool
	pageWidth, pageHight int
	begun                time.Time
}

// The buttons, each with the event that it sends.
var coverButtons = []struct {
	event, label string
	primary      bool
	small        bool
}{
	{signinRetry, "重试", true, false}, {signinCancel, "取消", false, false}, {signinBrowser, "改用浏览器", false, false},
	{"email", "复制邮箱", false, true}, {"password", "复制密码", false, true}, {"code", "复制两步码", false, true}, {signinBrowser + "-bar", "改用浏览器", false, true},
}

const (
	wsChild, wsVisible, wsClipSiblings, wsTabStop = 0x40000000, 0x10000000, 0x04000000, 0x00010000
	bsOwnerDraw                                   = 0xB
	wmDestroy, wmPaint, wmEraseBkgnd, wmSetFont   = 0x2, 0xF, 0x14, 0x30
	wmDrawItem, wmTimer, wmCommand, wmCtlStatic   = 0x2B, 0x113, 0x111, 0x138
	swpNoSize, swpNoMove, swpNoZOrder, swpNoAct   = 0x1, 0x2, 0x4, 0x10
	dtCentre, dtMiddle, dtSingle, dtWrap, dtMeas  = 0x1, 0x4, 0x20, 0x10, 0x400
	odsSelected, odsFocus                         = 0x1, 0x10
	coverTick                                     = 40 // ms
	coverClass                                    = "AcctsSigninCover"
)

var (
	gdi32          = windows.NewLazySystemDLL("gdi32.dll")
	uRegister      = user32.NewProc("RegisterClassExW")
	uCreate        = user32.NewProc("CreateWindowExW")
	uDefault       = user32.NewProc("DefWindowProcW")
	uShow          = user32.NewProc("ShowWindow")
	uPlace         = user32.NewProc("SetWindowPos")
	uRect          = user32.NewProc("GetWindowRect")
	uClient        = user32.NewProc("GetClientRect")
	uText          = user32.NewProc("SetWindowTextW")
	uSend          = user32.NewProc("SendMessageW")
	uTimer         = user32.NewProc("SetTimer")
	uInvalidate    = user32.NewProc("InvalidateRect")
	uBegin         = user32.NewProc("BeginPaint")
	uEnd           = user32.NewProc("EndPaint")
	uGetDC         = user32.NewProc("GetDC")
	uReleaseDC     = user32.NewProc("ReleaseDC")
	uFill          = user32.NewProc("FillRect")
	uDraw          = user32.NewProc("DrawTextW")
	uFocusRect     = user32.NewProc("DrawFocusRect")
	uFocus         = user32.NewProc("SetFocus")
	uAbove         = user32.NewProc("GetWindow")
	uDPI           = user32.NewProc("GetDpiForWindow")
	uSetProp       = user32.NewProc("SetPropW")
	uSystem        = user32.NewProc("SystemParametersInfoW")
	gFont          = gdi32.NewProc("CreateFontW")
	gBrush         = gdi32.NewProc("CreateSolidBrush")
	gDelete        = gdi32.NewProc("DeleteObject")
	gSelect        = gdi32.NewProc("SelectObject")
	gInk           = gdi32.NewProc("SetTextColor")
	gGround        = gdi32.NewProc("SetBkColor")
	gMode          = gdi32.NewProc("SetBkMode")
	gBits          = gdi32.NewProc("SetDIBitsToDevice")
	gRegion        = gdi32.NewProc("CreateRectRgn")
	gCombine       = gdi32.NewProc("CombineRgn")
	uSetRegion     = user32.NewProc("SetWindowRgn")
	coverOfProcess *signinCover // the process has one window
)

type wndClassEx struct {
	size, style                        uint32
	proc                               uintptr
	clsExtra, wndExtra                 int32
	instance, icon, cursor, background uintptr
	menu, name                         *uint16
	iconSmall                          uintptr
}

type paintStruct struct {
	dc                 uintptr
	erase              int32
	area               winRect
	restore, incUpdate int32
	reserved           [32]byte
}

type drawItem struct {
	kind, id, item, action, state uint32
	window, dc                    uintptr
	area                          winRect
	data                          uintptr
}

type bitmapInfo struct {
	size                       uint32
	width, height              int32
	planes, bits               uint16
	compression, image         uint32
	xPerMetre, yPerMetre       int32
	used, important, noColours uint32
}

func gdiColour(c rgb) uintptr { return uintptr(c>>16&255 | c&0xFF00 | c&255<<16) }

func (c *signinCover) px(v int) int { return scaleDIP(v, c.dpi) }

// newSigninCover puts the cover into a window. It runs on the thread of the
// window, like everything else here.
func newSigninCover(main uintptr, pageHeight int, send func(string)) *signinCover {
	c := &signinCover{main: main, send: send, buttons: map[string]uintptr{}, colours: coverTheme(appsUseDarkMode()), begun: time.Now(), pageWidth: pageWidth, pageHight: pageHeight}
	coverOfProcess = c
	animated := int32(1)
	uSystem.Call(0x1042 /* are there animations */, 0, uintptr(unsafe.Pointer(&animated)), 0)
	c.still = animated == 0
	name, _ := windows.UTF16PtrFromString(coverClass)
	class := wndClassEx{proc: windows.NewCallback(coverProc), name: name}
	class.size = uint32(unsafe.Sizeof(class))
	uRegister.Call(uintptr(unsafe.Pointer(&class)))
	c.plate = c.child(0, coverClass, "", wsClipSiblings|0x02000000 /* clip the controls */, 0)
	c.title, c.detail, c.note = c.child(c.plate, "STATIC", "", 0, 0), c.child(c.plate, "STATIC", "", 0, 0), c.child(c.plate, "STATIC", "", 0, 0)
	for i, b := range coverButtons {
		c.buttons[b.event] = c.child(c.plate, "BUTTON", b.label, bsOwnerDraw|wsTabStop, i+1)
	}
	c.scale()
	uTimer.Call(c.plate, 1, coverTick, 0)
	c.show(signin.Status{Step: "正在打开登录页"})
	return c
}

func (c *signinCover) child(parent uintptr, class, text string, style, id int) uintptr {
	if parent == 0 {
		parent = c.main
	}
	k, _ := windows.UTF16PtrFromString(class)
	t, _ := windows.UTF16PtrFromString(text)
	h, _, _ := uCreate.Call(0, uintptr(unsafe.Pointer(k)), uintptr(unsafe.Pointer(t)), uintptr(wsChild|style), 0, 0, 0, 0, parent, uintptr(id), 0, 0)
	return h
}

// scale makes the fonts for the screen that the window is on.
func (c *signinCover) scale() {
	dpi, _, _ := uDPI.Call(c.main)
	c.dpi = uint32(max(dpi, 96))
	font := func(size, weight int) uintptr {
		face, _ := windows.UTF16PtrFromString("Microsoft YaHei UI")
		h, _, _ := gFont.Call(uintptr(-c.px(size)), 0, 0, 0, uintptr(weight), 0, 0, 0, 1, 0, 0, 5, 0, uintptr(unsafe.Pointer(face)))
		return h
	}
	for _, old := range []uintptr{c.bold, c.plain, c.strong, c.brush, c.barBrush} {
		if old != 0 {
			gDelete.Call(old)
		}
	}
	c.bold, c.plain, c.strong = font(15, 600), font(13, 400), font(14, 600)
	c.brush, _, _ = gBrush.Call(gdiColour(c.colours.plate))
	c.barBrush, _, _ = gBrush.Call(gdiColour(c.colours.bar))
	uSend.Call(c.title, wmSetFont, c.bold, 1)
	uSend.Call(c.detail, wmSetFont, c.plain, 1)
	uSend.Call(c.note, wmSetFont, c.strong, 1)
}

func (c *signinCover) covered() bool { return c.status.covered() }

func (c *signinCover) set(h uintptr, text string) {
	t, _ := windows.UTF16PtrFromString(text)
	uText.Call(h, uintptr(unsafe.Pointer(t)))
}

// show changes what the cover says, and the size of the window where necessary.
func (c *signinCover) show(s signin.Status) {
	turned := !c.shown || c.status.Show != s.Show || c.status.Hole.W != s.Hole.W || c.status.Hole.H != s.Hole.H
	c.shown = true
	c.status.set(s, time.Now())
	c.write()
	if turned {
		c.resize()
	} else if s.Show == signin.ShowHole {
		c.follow()
	}
	c.layout()
}

// follow moves the page, so that the same part of it stays in the hole.
func (c *signinCover) follow() {
	c.props()
	// Wails places the page when the size of its window changes.
	w, h := c.client()
	uSend.Call(c.main, 0x5 /* WM_SIZE */, 0, uintptr(uint32(w)&0xFFFF|uint32(h)<<16))
}

// write puts the texts into their places, and says whether anything changed.
func (c *signinCover) write() bool {
	t := c.status.says(time.Now())
	if t == c.text {
		return false
	}
	c.text = t
	c.set(c.title, t.Title)
	c.set(c.detail, t.Detail)
	c.set(c.note, t.Bar)
	return true
}

// height measures a text of a width.
func (c *signinCover) height(text string, font uintptr, width int) int {
	dc, _, _ := uGetDC.Call(c.plate)
	defer uReleaseDC.Call(c.plate, dc)
	old, _, _ := gSelect.Call(dc, font)
	r := winRect{Right: int32(width)}
	t, _ := windows.UTF16FromString(text)
	uDraw.Call(dc, uintptr(unsafe.Pointer(&t[0])), uintptr(len(t)-1), uintptr(unsafe.Pointer(&r)), dtWrap|dtMeas)
	gSelect.Call(dc, old)
	return int(r.Bottom)
}

func (c *signinCover) barHeight(width int) int {
	h := c.height(c.status.says(time.Now()).Bar, c.strong, width-2*c.px(16)) + 2*c.px(12)
	if c.status.Show == signin.ShowPage {
		h += c.px(38)
	}
	return h
}

func (c *signinCover) client() (w, h int) {
	var r winRect
	uClient.Call(c.main, uintptr(unsafe.Pointer(&r)))
	return int(r.Right), int(r.Bottom)
}

// resize keeps the middle of the top edge where it is.
func (c *signinCover) resize() {
	var outer winRect
	uRect.Call(c.main, uintptr(unsafe.Pointer(&outer)))
	cw, ch := c.client()
	frameW, frameH := int(outer.Right-outer.Left)-cw, int(outer.Bottom-outer.Top)-ch
	w, h := c.px(coverWidth), c.px(coverHeight)
	if c.status.Show == signin.ShowHole {
		l := layoutHole(c.status.Hole)
		w, h = c.px(l.Width), c.px(l.Height)
	}
	if !c.covered() {
		w = c.px(c.pageWidth)
		h = c.px(c.pageHight) + c.barHeight(w)
	}
	w, h = w+frameW, h+frameH
	x, y := (int(outer.Left)+int(outer.Right)-w)/2, int(outer.Top)
	if mi, _, ok := monitorAt(winPoint{(outer.Left + outer.Right) / 2, outer.Top}); ok {
		room := mi.RcWork.toRect()
		w, h = min(w, room.W), min(h, room.H)
		x, y = clampInt(x, room.X, room.right()-w), clampInt(y, room.Y, room.bottom()-h)
	}
	c.props()
	uPlace.Call(c.main, 0, uintptr(x), uintptr(y), uintptr(w), uintptr(h), swpNoZOrder|swpNoAct)
}

// props tells the changed Wails where the page belongs, see cmd/wailspatch. It
// keeps its size under the cover, and begins below the bar.
func (c *signinCover) props() {
	set := func(name string, v int) {
		n, _ := windows.UTF16PtrFromString(name)
		uSetProp.Call(c.main, uintptr(unsafe.Pointer(n)), uintptr(v))
	}
	left, top, w, h := 0, 0, 0, 0
	if c.covered() {
		w, h = c.px(c.pageWidth), c.px(c.pageHight)
		if c.status.Show == signin.ShowHole {
			l := layoutHole(c.status.Hole)
			left, top = c.px(l.Left)-c.px(c.status.Hole.X), c.px(l.Top)-c.px(c.status.Hole.Y)
		}
	} else {
		cw, _ := c.client()
		top = c.barHeight(max(cw, c.px(c.pageWidth)))
	}
	set("AcctsPageLeft", left)
	set("AcctsPageTop", top)
	set("AcctsPageWidth", w)
	set("AcctsPageHeight", h)
}

func (c *signinCover) place(h uintptr, x, y, w, high int, visible bool) {
	uPlace.Call(h, 0, uintptr(x), uintptr(y), uintptr(w), uintptr(high), swpNoZOrder|swpNoAct)
	uShow.Call(h, uintptr(map[bool]int{true: 5, false: 0}[visible]))
}

func (c *signinCover) layout() {
	w, h := c.client()
	covered := c.covered()
	if !covered {
		h = c.barHeight(w)
	}
	uPlace.Call(c.plate, 0 /* to the top */, 0, 0, uintptr(w), uintptr(h), swpNoAct)
	c.cut(w, h)
	uShow.Call(c.plate, 5)
	left := c.px(22 + c.signSize() + 12)
	if c.status.Show == signin.ShowHole {
		left = c.px(22)
	}
	wide := w - left - c.px(22)
	c.place(c.title, left, c.px(24), wide, c.px(22), covered)
	c.place(c.detail, left, c.px(50), wide, max(h-c.px(50)-c.px(58), 0), covered)
	c.place(c.note, c.px(16), c.px(12), w-2*c.px(16), max(c.barHeight(w)-c.px(12), 0), !covered && c.status.Show == signin.ShowCheck)
	if c.status.Show == signin.ShowPage {
		c.place(c.note, c.px(16), c.px(12), w-2*c.px(16), h-c.px(12)-c.px(46), true)
	}
	right, across := w-c.px(22), c.px(16)
	for _, b := range coverButtons {
		text := c.width(b.label, b.small)
		handle := c.buttons[b.event]
		if b.small {
			c.place(handle, across, h-c.px(12)-c.px(28), text, c.px(28), c.status.Show == signin.ShowPage)
			across += text + c.px(6)
			continue
		}
		visible := map[string]bool{signin.ShowCover: b.event == signinCancel, signin.ShowError: b.event != signinCancel, signin.ShowLate: b.event != signinBrowser, signin.ShowHole: b.event == signinCancel}[c.status.Show]
		c.place(handle, right-text, h-c.px(18)-c.px(34), text, c.px(34), visible)
		if visible {
			right -= text + c.px(8)
		}
	}
	uInvalidate.Call(c.plate, 0, 0)
}

// cut takes the hole out of the cover. What is not there gets no clicks either:
// they go to the page below.
func (c *signinCover) cut(w, h int) {
	if c.status.Show != signin.ShowHole {
		uSetRegion.Call(c.plate, 0, 1)
		return
	}
	l := layoutHole(c.status.Hole)
	x, y := c.px(l.Left), c.px(l.Top)
	all, _, _ := gRegion.Call(0, 0, uintptr(w), uintptr(h))
	hole, _, _ := gRegion.Call(uintptr(x), uintptr(y), uintptr(x+c.px(c.status.Hole.W)), uintptr(y+c.px(c.status.Hole.H)))
	gCombine.Call(all, all, hole, 4 /* without */)
	gDelete.Call(hole)
	uSetRegion.Call(c.plate, all, 1) // which owns it from here on
}

func (c *signinCover) width(label string, small bool) int {
	side, size := 14, 13
	if small {
		side, size = 10, 12
	}
	return c.px(2*side + size*len([]rune(label)))
}

func (c *signinCover) blit(dc uintptr, x, y int, p *picture) {
	info := bitmapInfo{width: int32(p.w), height: int32(-p.h), planes: 1, bits: 32}
	info.size = uint32(unsafe.Sizeof(info))
	gBits.Call(dc, uintptr(x), uintptr(y), uintptr(p.w), uintptr(p.h), 0, 0, 0, uintptr(p.h), uintptr(unsafe.Pointer(&p.pix[0])), uintptr(unsafe.Pointer(&info)), 0)
	runtime.KeepAlive(p)
}

// signSize is larger for the ring of a countdown, which has to be read.
func (c *signinCover) signSize() int {
	if c.text.Share >= 0 {
		return 28
	}
	return 18
}

// sign draws the ring, or the mark that something went wrong.
func (c *signinCover) sign(dc uintptr) {
	if !c.covered() || c.status.Show == signin.ShowHole {
		return
	}
	size, line := c.signSize(), float64(c.px(24))/10
	p := newPicture(c.px(size), c.px(size), c.colours.plate)
	switch {
	case c.status.Show != signin.ShowCover:
		p.alert(c.colours.warn, c.colours.plate)
	case c.text.Share >= 0:
		ink := accentColour
		if c.text.Urgent {
			ink = c.colours.warn
		}
		p.left(c.colours.edge, ink, line, c.text.Share)
	default:
		turn := 0.0
		if !c.still {
			turn = float64(time.Since(c.begun)%(800*time.Millisecond)) / float64(800*time.Millisecond)
		}
		p.ring(c.colours.edge, accentColour, line, turn)
	}
	c.blit(dc, c.px(22), c.px(26), p)
}

func (c *signinCover) drawButton(d *drawItem) {
	if d.id == 0 || int(d.id) > len(coverButtons) {
		return
	}
	b := coverButtons[d.id-1]
	fill, edge, ink, ground := c.colours.button, c.colours.edge, c.colours.ink, c.colours.plate
	if b.primary {
		fill, edge, ink = accentColour, accentColour, 0xFFFFFF
	}
	if b.small {
		ground = c.colours.bar
	}
	if d.state&odsSelected != 0 {
		fill = edge
	}
	p := newPicture(int(d.area.Right), int(d.area.Bottom), ground)
	p.button(fill, edge, float64(c.px(9)), float64(max(c.px(1), 1)))
	c.blit(d.dc, 0, 0, p)
	gMode.Call(d.dc, 1)
	gInk.Call(d.dc, gdiColour(ink))
	old, _, _ := gSelect.Call(d.dc, c.plain)
	t, _ := windows.UTF16FromString(b.label)
	uDraw.Call(d.dc, uintptr(unsafe.Pointer(&t[0])), uintptr(len(t)-1), uintptr(unsafe.Pointer(&d.area)), dtCentre|dtMiddle|dtSingle)
	gSelect.Call(d.dc, old)
	if d.state&odsFocus != 0 {
		in := winRect{d.area.Left + 4, d.area.Top + 4, d.area.Right - 4, d.area.Bottom - 4}
		uFocusRect.Call(d.dc, uintptr(unsafe.Pointer(&in)))
	}
}

func coverProc(h, msg, wp, lp uintptr) uintptr {
	c := coverOfProcess
	if c == nil || c.plate != 0 && h != c.plate {
		r, _, _ := uDefault.Call(h, msg, wp, lp)
		return r
	}
	switch msg {
	case wmEraseBkgnd:
		return 1
	case wmPaint:
		var ps paintStruct
		dc, _, _ := uBegin.Call(h, uintptr(unsafe.Pointer(&ps)))
		brush := c.brush
		if !c.covered() {
			brush = c.barBrush
		}
		uFill.Call(dc, uintptr(unsafe.Pointer(&ps.area)), brush)
		c.sign(dc)
		uEnd.Call(h, uintptr(unsafe.Pointer(&ps)))
		return 0
	case wmTimer:
		// The window of WebView2 comes later than the cover, and on top.
		if above, _, _ := uAbove.Call(h, 3); above != 0 {
			uPlace.Call(h, 0, 0, 0, 0, 0, swpNoSize|swpNoMove|swpNoAct)
		}
		if c.status.Show == signin.ShowCover && (c.write() || c.text.Share < 0 && !c.still) {
			dc, _, _ := uGetDC.Call(h)
			c.sign(dc)
			uReleaseDC.Call(h, dc)
		}
		return 0
	case wmCtlStatic:
		ink, ground, brush := c.colours.ink, c.colours.plate, c.brush
		switch lp {
		case c.detail:
			if ink = c.colours.soft; c.text.Urgent {
				ink = c.colours.warn
			}
		case c.note:
			ink, ground, brush = c.colours.warn, c.colours.bar, c.barBrush
		}
		gInk.Call(wp, gdiColour(ink))
		gGround.Call(wp, gdiColour(ground))
		return brush
	case wmDrawItem:
		c.drawButton(drawItemAt(lp))
		return 1
	case wmCommand:
		if id := int(wp & 0xFFFF); wp>>16 == 0 && id > 0 && id <= len(coverButtons) {
			event := coverButtons[id-1].event
			if event == signinBrowser+"-bar" {
				event = signinBrowser
			}
			c.send(event)
		}
		return 0
	}
	r, _, _ := uDefault.Call(h, msg, wp, lp)
	return r
}

// drawItemAt reads what Windows points to in a message.
func drawItemAt(address uintptr) *drawItem {
	return *(**drawItem)(unsafe.Pointer(&address))
}

// watch follows the size of the main window. It sees every message first.
func (c *signinCover) watch(h uintptr, msg uint32) {
	const wmSize, wmDPIChanged = 0x5, 0x2E0
	if h != c.main {
		return
	}
	switch msg {
	case wmSize:
		c.props()
		c.layout()
	case wmDPIChanged:
		c.scale()
		c.props()
		c.layout()
	}
}
