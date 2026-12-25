package main

import (
	"runtime"
	"slices"
	"time"
	"unsafe"

	"github.com/ninjaz0/oliver-helper-accts/clients/desktop/internal/brand"
	"github.com/ninjaz0/oliver-helper-accts/internal/signin"
	"golang.org/x/sys/windows"
)

// signinCover lies over the page in the same window, as a child window above
// that of WebView2. Chromium only looks at the outer windows to tell whether a
// page can be seen, so for the page nothing changes. When there is something to
// do on the page, the cover shrinks to a bar above it.
type signinCover struct {
	main, plate              uintptr
	title, clock, detail, up uintptr // texts, the last one above the page
	texts                    map[uintptr]string
	buttons                  map[string]uintptr
	proc                     uintptr // of every button
	send                     func(event string)
	dpi                      uint32
	colours                  coverColours
	brush                    uintptr
	bold, plain, small       uintptr // fonts
	status                   coverState
	text                     coverSays
	still                    bool // the person wants no motion
	from                     float64
	since                    time.Time // when the bar began to move from there
	shown                    bool
	folded                   bool // it was minimized when its size changed
	keys                     bool // somebody uses the keyboard, so show where it is
	pageWidth, pageHight     int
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
	wmActivate, wmSetFocus, wmKeyDown, bmClick    = 0x6, 0x7, 0x100, 0xF5
	swpNoSize, swpNoMove, swpNoZOrder, swpNoAct   = 0x1, 0x2, 0x4, 0x10
	dtCentre, dtMiddle, dtSingle, dtWrap, dtMeas  = 0x1, 0x4, 0x20, 0x10, 0x400
	odsSelected, odsFocus                         = 0x1, 0x10
	coverTick                                     = 15 // ms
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
	uZoomed        = user32.NewProc("IsZoomed")
	uIconic        = user32.NewProc("IsIconic")
	uFront         = user32.NewProc("GetForegroundWindow")
	uToFront       = user32.NewProc("SetForegroundWindow")
	uFocused       = user32.NewProc("GetFocus")
	uInside        = user32.NewProc("IsChild")
	uSeen          = user32.NewProc("IsWindowVisible")
	uKey           = user32.NewProc("GetKeyState")
	uSetLong       = user32.NewProc("SetWindowLongPtrW")
	uCallProc      = user32.NewProc("CallWindowProcW")
	uStyle         = user32.NewProc("GetWindowLongW")
	uSetStyle      = user32.NewProc("SetWindowLongW")
	uSystem        = user32.NewProc("SystemParametersInfoW")
	gFont          = gdi32.NewProc("CreateFontW")
	gBrush         = gdi32.NewProc("CreateSolidBrush")
	gDelete        = gdi32.NewProc("DeleteObject")
	gSelect        = gdi32.NewProc("SelectObject")
	gInk           = gdi32.NewProc("SetTextColor")
	gGround        = gdi32.NewProc("SetBkColor")
	gMode          = gdi32.NewProc("SetBkMode")
	uIcon          = user32.NewProc("CreateIconFromResourceEx")
	dAttribute     = windows.NewLazySystemDLL("dwmapi.dll").NewProc("DwmSetWindowAttribute")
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
	c := &signinCover{main: main, send: send, buttons: map[string]uintptr{}, texts: map[uintptr]string{}, colours: coverTheme(appsUseDarkMode()), pageWidth: pageWidth, pageHight: pageHeight}
	coverOfProcess = c
	animated := int32(1)
	uSystem.Call(0x1042 /* are there animations */, 0, uintptr(unsafe.Pointer(&animated)), 0)
	c.still = animated == 0
	c.dress()
	name, _ := windows.UTF16PtrFromString(coverClass)
	class := wndClassEx{proc: windows.NewCallback(coverProc), name: name}
	class.size = uint32(unsafe.Sizeof(class))
	uRegister.Call(uintptr(unsafe.Pointer(&class)))
	c.plate = c.child(0, coverClass, "", wsClipSiblings|0x02000000 /* clip the controls */, 0)
	const right, noPrefix = 0x2, 0x80
	c.title, c.clock = c.child(c.plate, "STATIC", "", noPrefix, 0), c.child(c.plate, "STATIC", "", right|noPrefix, 0)
	c.detail, c.up = c.child(c.plate, "STATIC", "", noPrefix, 0), c.child(c.plate, "STATIC", "", noPrefix, 0)
	keys := windows.NewCallback(buttonProc)
	for i, b := range coverButtons {
		h := c.child(c.plate, "BUTTON", b.label, bsOwnerDraw|wsTabStop, i+1)
		c.buttons[b.event] = h
		c.proc, _, _ = uSetLong.Call(h, ^uintptr(3) /* its procedure */, keys)
	}
	c.scale()
	uTimer.Call(c.plate, 1, coverTick, 0)
	c.show(signin.Status{Step: "正在打开登录页"})
	return c
}

// dress makes the title bar one with the canvas, and gives the window the icon of
// this program. Windows 10 keeps its own colours.
func (c *signinCover) dress() {
	set := func(attribute uintptr, v uint32) { dAttribute.Call(c.main, attribute, uintptr(unsafe.Pointer(&v)), 4) }
	dark := uint32(0)
	if c.colours == coverTheme(true) {
		dark = 1
	}
	set(20 /* dark buttons */, dark)
	set(35 /* caption */, uint32(gdiColour(c.colours.canvas)))
	set(36 /* its text */, uint32(gdiColour(c.colours.ink)))
	for kind, size := range []int{16, 32} { // the small one, and the one of the task bar
		size = scaleDIP(size, uint32(max(windowDPI(c.main), 96)))
		raw := brand.PNG(brand.TileIcon(size))
		if icon, _, _ := uIcon.Call(uintptr(unsafe.Pointer(&raw[0])), uintptr(len(raw)), 1, 0x00030000, uintptr(size), uintptr(size), 0); icon != 0 {
			uSend.Call(c.main, 0x80 /* WM_SETICON */, uintptr(kind), icon)
		}
		runtime.KeepAlive(raw)
	}
}

func windowDPI(h uintptr) uintptr {
	dpi, _, _ := uDPI.Call(h)
	return dpi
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
	c.dpi = uint32(max(windowDPI(c.main), 96))
	font := func(size, weight int) uintptr {
		face, _ := windows.UTF16PtrFromString("Microsoft YaHei UI")
		h, _, _ := gFont.Call(uintptr(-c.px(size)), 0, 0, 0, uintptr(weight), 0, 0, 0, 1, 0, 0, 5, 0, uintptr(unsafe.Pointer(face)))
		return h
	}
	for _, old := range []uintptr{c.bold, c.plain, c.small, c.brush} {
		if old != 0 {
			gDelete.Call(old)
		}
	}
	c.bold, c.plain, c.small = font(15, 600), font(13, 400), font(12, 400)
	c.brush, _, _ = gBrush.Call(gdiColour(c.colours.canvas))
	for h, f := range map[uintptr]uintptr{c.title: c.bold, c.up: c.bold, c.clock: c.plain, c.detail: c.plain} {
		uSend.Call(h, wmSetFont, f, 1)
	}
}

func (c *signinCover) covered() bool { return c.status.covered() }

// set changes a text only if it is another one, so that nothing flickers.
func (c *signinCover) set(h uintptr, text string) {
	if old, ok := c.texts[h]; ok && old == text {
		return
	}
	c.texts[h] = text
	t, _ := windows.UTF16PtrFromString(text)
	uText.Call(h, uintptr(unsafe.Pointer(t)))
}

// show changes what the cover says, and the size of the window where necessary.
func (c *signinCover) show(s signin.Status) {
	turned := !c.shown || c.status.Show != s.Show || c.status.Hole.W != s.Hole.W || c.status.Hole.H != s.Hole.H
	was := c.text
	c.shown = true
	c.status.set(s, time.Now())
	c.write()
	if turned {
		c.resize()
	} else if s.Show == signin.ShowHole {
		c.follow()
	}
	// Texts change by themselves. Only what appears or goes needs a new layout.
	if turned || was.Alert != c.text.Alert || (was.Time == "") != (c.text.Time == "") || was.Detail != c.text.Detail || was.Strip != c.text.Strip && !c.covered() {
		c.layout()
	}
	if turned {
		c.focus()
	}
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
	now := time.Now()
	t := c.status.says(now)
	if t == c.text {
		return false
	}
	// The bar slides from step to step. The time that is left just is what it is.
	if t.Counting || c.text.Counting || c.text.Fill < 0 || t.Fill < c.text.Fill || c.still {
		c.from, c.since = t.Fill, time.Time{}
	} else if t.Fill != c.text.Fill {
		c.from, c.since = c.fill(now), now
	}
	if t.Urgent != c.text.Urgent {
		uInvalidate.Call(c.clock, 0, 1)
	}
	c.text = t
	c.set(c.title, t.Title)
	c.set(c.clock, t.Time)
	c.set(c.detail, t.Detail)
	c.set(c.up, t.Strip)
	return true
}

// fill is how far the bar is right now.
func (c *signinCover) fill(now time.Time) float64 {
	return c.from + (c.text.Fill-c.from)*ease(float64(now.Sub(c.since))/float64(barTime))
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

// The strip above the page has the mark in its small size, and a text.
func (c *signinCover) stripText(width int) (left, top, wide, high int) {
	left, top = c.px(coverSide+24+14), c.px(10)
	wide = width - left - c.px(coverSide)
	return left, top, wide, max(c.height(c.status.says(time.Now()).Strip, c.bold, wide), c.px(24))
}

func (c *signinCover) barHeight(width int) int {
	_, top, _, high := c.stripText(width)
	h := top + high + c.px(16)
	if c.status.Show == signin.ShowPage {
		h += c.px(coverButtonS + 12)
	}
	return h
}

func (c *signinCover) client() (w, h int) {
	var r winRect
	uClient.Call(c.main, uintptr(unsafe.Pointer(&r)))
	return int(r.Right), int(r.Bottom)
}

// resize keeps the middle of the top edge where it is. There is nothing to
// enlarge about the cover, so only the page can fill the screen.
func (c *signinCover) resize() {
	const styleIndex, maximizeBox, restore, frameChanged = ^uintptr(15), 0x00010000, 9, 0x20
	if c.folded = c.iconic(); c.folded {
		return // it has no size to speak of, see wmTimer
	}
	if zoomed, _, _ := uZoomed.Call(c.main); zoomed != 0 {
		uShow.Call(c.main, restore)
	}
	style, _, _ := uStyle.Call(c.main, styleIndex)
	if style |= maximizeBox; c.covered() {
		style &^= maximizeBox
	}
	uSetStyle.Call(c.main, styleIndex, style)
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
	uPlace.Call(c.main, 0, uintptr(x), uintptr(y), uintptr(w), uintptr(h), swpNoZOrder|swpNoAct|frameChanged)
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
	covered, t := c.covered(), c.text
	if !covered {
		h = c.barHeight(w)
	}
	uPlace.Call(c.plate, 0 /* to the top */, 0, 0, uintptr(w), uintptr(h), swpNoAct)
	c.cut(w, h)
	uShow.Call(c.plate, 5)
	left, right := c.px(coverText), w-c.px(coverSide)
	top := 19
	switch {
	case t.Detail != "":
		top = 17
	case t.Fill < 0:
		top = 27
	}
	room := right - left
	if t.Time != "" {
		room -= c.px(76)
	}
	c.place(c.title, left, c.px(top), room, c.px(22), covered)
	c.place(c.clock, right-c.px(76), c.px(top+1), c.px(76), c.px(20), covered && t.Time != "")
	c.place(c.detail, left, c.px(39), right-left, c.px(40), covered && t.Detail != "")
	x, y, wide, high := c.stripText(w)
	c.place(c.up, x, y+c.px(1), wide, high, !covered)
	across := x
	for _, b := range coverButtons {
		text := c.width(b.label, b.small)
		handle := c.buttons[b.event]
		if b.small {
			c.place(handle, across, h-c.px(16+coverButtonS), text, c.px(coverButtonS), c.status.Show == signin.ShowPage)
			across += text + c.px(8)
			continue
		}
		visible := map[string]bool{signin.ShowCover: b.event == signinCancel, signin.ShowError: b.event != signinCancel, signin.ShowLate: b.event != signinBrowser, signin.ShowHole: b.event == signinCancel, signin.ShowPause: b.event == signinCancel}[c.status.Show]
		c.place(handle, right-text, h-c.px(20+coverButton), text, c.px(coverButton), visible)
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

// paint draws what no control does: the mark and the bar.
func (c *signinCover) paint(dc uintptr) {
	if !c.covered() {
		p := newPicture(c.px(24), c.px(24), c.colours.canvas)
		p.brand(c.colours.tile)
		c.blit(dc, c.px(coverSide), c.px(10), p)
		return
	}
	p := newPicture(c.px(coverMark), c.px(coverMark), c.colours.canvas)
	if c.text.Alert {
		p.alert(c.colours.warnTile, c.colours.warn)
	} else {
		p.brand(c.colours.tile)
	}
	c.blit(dc, c.px(coverSide), c.px(18), p)
	c.meter(dc)
}

func (c *signinCover) meter(dc uintptr) {
	if !c.covered() || c.text.Fill < 0 {
		return
	}
	w, _ := c.client()
	ink := accentColour
	if c.text.Urgent {
		ink = c.colours.warnFill
	}
	p := newPicture(max(w-c.px(coverText)-c.px(coverSide), 1), c.px(6), c.colours.canvas)
	p.meter(c.colours.track, ink, c.fill(time.Now()))
	c.blit(dc, c.px(coverText), c.px(50), p)
}

func (c *signinCover) drawButton(d *drawItem) {
	if d.id == 0 || int(d.id) > len(coverButtons) {
		return
	}
	b := coverButtons[d.id-1]
	fill, press, ink := c.colours.button, c.colours.press, c.colours.ink
	if b.primary {
		fill, press, ink = accentColour, accentPress, 0xFFFFFF
	}
	if d.state&odsSelected != 0 {
		fill = press
	}
	edge, font := c.colours.edge, c.plain
	if b.primary {
		edge = fill
	}
	if b.small {
		font = c.small
	}
	p := newPicture(int(d.area.Right), int(d.area.Bottom), c.colours.canvas)
	p.button(fill, edge, float64(c.px(10)), float64(max(c.px(1), 1)))
	c.blit(d.dc, 0, 0, p)
	gMode.Call(d.dc, 1)
	gInk.Call(d.dc, gdiColour(ink))
	old, _, _ := gSelect.Call(d.dc, font)
	t, _ := windows.UTF16FromString(b.label)
	uDraw.Call(d.dc, uintptr(unsafe.Pointer(&t[0])), uintptr(len(t)-1), uintptr(unsafe.Pointer(&d.area)), dtCentre|dtMiddle|dtSingle)
	gSelect.Call(d.dc, old)
	if d.state&odsFocus != 0 && c.keys {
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
		uFill.Call(dc, uintptr(unsafe.Pointer(&ps.area)), c.brush)
		c.paint(dc)
		uEnd.Call(h, uintptr(unsafe.Pointer(&ps)))
		return 0
	case wmTimer:
		// The window of WebView2 comes later than the cover, and on top.
		if above, _, _ := uAbove.Call(h, 3); above != 0 {
			uPlace.Call(h, 0, 0, 0, 0, 0, swpNoSize|swpNoMove|swpNoAct)
		}
		if c.folded && !c.iconic() {
			c.resize()
			c.layout()
		}
		if c.keepsKeys() && !c.holdsKeys() {
			c.focus()
		}
		// Once more after the bar has arrived, to have it there exactly.
		if c.write() || !c.since.IsZero() {
			if time.Since(c.since) > barTime {
				c.since = time.Time{}
			}
			dc, _, _ := uGetDC.Call(h)
			c.meter(dc)
			uReleaseDC.Call(h, dc)
		}
		return 0
	case wmCtlStatic:
		ink := c.colours.ink
		if lp == c.detail || lp == c.clock {
			if ink = c.colours.soft; c.text.Urgent {
				ink = c.colours.warn
			}
		}
		gInk.Call(wp, gdiColour(ink))
		gGround.Call(wp, gdiColour(c.colours.canvas))
		return c.brush
	case wmDrawItem:
		c.drawButton(drawItemAt(lp))
		return 1
	case wmKeyDown:
		c.key(h, wp)
		return 0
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

func (c *signinCover) iconic() bool {
	yes, _, _ := uIconic.Call(c.main)
	return yes != 0
}

// While the page is covered, no key may reach it: one that is typed into a
// password makes that wrong. Wails and WebView2 like to give it the focus.
func (c *signinCover) focus() {
	if front, _, _ := uFront.Call(); front != c.main {
		return
	}
	to := c.main // Wails hands it on to the page
	if c.keepsKeys() {
		// A key that is meant for something else must not press "取消".
		if to = c.plate; c.status.failed() && c.status.Show != signin.ShowPause {
			to = c.buttons[signinRetry]
		}
	}
	uFocus.Call(to)
}

// A click into the hole needs the page to have the focus.
func (c *signinCover) keepsKeys() bool { return c.covered() && c.status.Show != signin.ShowHole }

func (c *signinCover) holdsKeys() bool {
	at, _, _ := uFocused.Call()
	inside, _, _ := uInside.Call(c.plate, at)
	seen, _, _ := uSeen.Call(at)
	front, _, _ := uFront.Call()
	return front != c.main || at == c.plate || inside != 0 && seen != 0
}

// bring puts the window in front of the others.
func (c *signinCover) bring() {
	const show, restore = 5, 9
	if seen, _, _ := uSeen.Call(c.main); seen == 0 {
		uShow.Call(c.main, show)
	} else if c.iconic() {
		uShow.Call(c.main, restore)
	}
	uToFront.Call(c.main)
	c.focus()
}

// key does what a dialog of Windows does with these keys.
func (c *signinCover) key(at, key uintptr) (done bool) {
	const tab, enter, shift = 0x9, 0xD, 0x10
	switch key {
	case enter:
		if at != c.plate {
			uSend.Call(at, bmClick, 0, 0)
		}
		return true
	case tab:
		var seen []uintptr
		for _, b := range coverButtons {
			if yes, _, _ := uSeen.Call(c.buttons[b.event]); yes != 0 {
				seen = append(seen, c.buttons[b.event])
			}
		}
		if len(seen) == 0 {
			return true
		}
		step, i := 1, slices.Index(seen, at)
		if held, _, _ := uKey.Call(shift); held&0x8000 != 0 {
			step, i = len(seen)-1, max(i, 0)
		}
		c.keys = true
		uFocus.Call(seen[(i+step)%len(seen)])
		return true
	}
	return false
}

func buttonProc(h, msg, wp, lp uintptr) uintptr {
	c := coverOfProcess
	if msg == wmKeyDown && c.key(h, wp) {
		return 0
	}
	r, _, _ := uCallProc.Call(c.proc, h, msg, wp, lp)
	return r
}

// watch follows the main window. It sees every message first, and may keep it.
func (c *signinCover) watch(h uintptr, msg uint32, wp uintptr) (taken bool) {
	const wmSize, wmDPIChanged = 0x5, 0x2E0
	if h != c.main {
		return false
	}
	switch msg {
	case wmActivate:
		if wp&0xFFFF == 0 || !c.keepsKeys() {
			return false
		}
		c.focus()
		return true
	case wmSetFocus:
		if !c.keepsKeys() {
			return false
		}
		c.focus()
		return true
	case wmSize:
		c.props()
		c.layout()
	case wmDPIChanged:
		c.scale()
		c.props()
		c.layout()
	}
	return false
}
