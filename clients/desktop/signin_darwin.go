//go:build darwin && cgo

package main

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework AppKit -framework WebKit -framework QuartzCore
#include <stdlib.h>
#include "signin_darwin.h"
*/
import "C"

import (
	"context"
	"errors"
	"sync"
	"time"
	"unsafe"

	"github.com/ninjaz0/oliver-helper-accts/internal/signin"
)

type evalAnswer struct{ text, origin, problem string }

// macSignin is the Go side of signin_darwin.m.
type macSignin struct {
	handle uintptr
	happen chan string

	mu     sync.Mutex
	native unsafe.Pointer // nil once it is closed
	calls  map[uint64]chan evalAnswer
	n      uint64
	status coverState
	tick   *time.Timer // while a countdown shows
}

// macSignins finds a window for a call from the native side, which may come
// after the window is gone.
var macSignins struct {
	sync.Mutex
	open map[uintptr]*macSignin
	n    uintptr
}

func openSigninWindow(link string) (signinWindow, error) {
	w := &macSignin{happen: make(chan string, 8), calls: map[uint64]chan evalAnswer{}}
	macSignins.Lock()
	if macSignins.open == nil {
		macSignins.open = map[uintptr]*macSignin{}
	}
	macSignins.n++
	w.handle = macSignins.n
	macSignins.open[w.handle] = w
	macSignins.Unlock()
	url, name := C.CString(link), C.CString("OliverACCTS/"+AppVersion)
	defer C.free(unsafe.Pointer(url))
	defer C.free(unsafe.Pointer(name))
	native := C.acctsSigninOpen(url, name, C.uintptr_t(w.handle))
	if native == nil {
		w.forget()
		return nil, errNoSigninWindow
	}
	w.mu.Lock()
	w.native = native
	w.mu.Unlock()
	return w, nil
}

func (w *macSignin) forget() {
	macSignins.Lock()
	delete(macSignins.open, w.handle)
	macSignins.Unlock()
}

func macSigninOf(handle C.uintptr_t) *macSignin {
	macSignins.Lock()
	defer macSignins.Unlock()
	return macSignins.open[uintptr(handle)]
}

//export acctsSigninEvent
func acctsSigninEvent(handle C.uintptr_t, name *C.char) {
	if w := macSigninOf(handle); w != nil {
		select {
		case w.happen <- C.GoString(name):
		default:
		}
	}
}

//export acctsSigninResult
func acctsSigninResult(handle C.uintptr_t, call C.uint64_t, text, origin, problem *C.char) {
	w := macSigninOf(handle)
	if w == nil {
		return
	}
	a := evalAnswer{C.GoString(text), C.GoString(origin), C.GoString(problem)}
	w.mu.Lock()
	ch := w.calls[uint64(call)]
	delete(w.calls, uint64(call))
	w.mu.Unlock()
	if ch != nil {
		ch <- a
	}
}

// with runs do with the native window, unless it is closed.
func (w *macSignin) with(do func(unsafe.Pointer)) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.native == nil {
		return false
	}
	do(w.native)
	return true
}

func (w *macSignin) Eval(ctx context.Context, script string) (string, string, error) {
	js := C.CString(script)
	defer C.free(unsafe.Pointer(js))
	ch := make(chan evalAnswer, 1)
	var id uint64
	if !w.with(func(native unsafe.Pointer) {
		w.n++
		id = w.n
		w.calls[id] = ch
		C.acctsSigninEval(native, C.uint64_t(id), js)
	}) {
		return "", "", errors.New("the window is closed")
	}
	select {
	case <-ctx.Done():
		w.mu.Lock()
		delete(w.calls, id)
		w.mu.Unlock()
		return "", "", ctx.Err()
	case a := <-ch:
		if a.problem != "" {
			return "", "", errors.New(a.problem)
		}
		return a.text, a.origin, nil
	}
}

func (w *macSignin) load(link string) {
	url := C.CString(link)
	defer C.free(unsafe.Pointer(url))
	w.with(func(native unsafe.Pointer) { C.acctsSigninLoad(native, url) })
}

func (w *macSignin) say(s signin.Status) {
	w.with(func(native unsafe.Pointer) {
		w.status.set(s, time.Now())
		w.write(native)
	})
}

// write shows the status, and goes on by itself while a countdown shows. The
// caller holds the lock.
func (w *macSignin) write(native unsafe.Pointer) {
	t := w.status.says(time.Now())
	text := func(s string) *C.char { return C.CString(s) }
	flag := func(b bool) C.int {
		if b {
			return 1
		}
		return 0
	}
	says := C.AcctsSays{title: text(t.Title), detail: text(t.Detail), time: text(t.Time), strip: text(t.Strip), show: text(w.status.Show),
		fill: C.double(t.Fill), counting: flag(t.Counting), urgent: flag(t.Urgent), alert: flag(t.Alert)}
	if h := w.status.Hole; w.status.Show == signin.ShowHole {
		l := layoutHole(h)
		says.hole.x, says.hole.y, says.hole.w, says.hole.h = C.double(h.X), C.double(h.Y), C.double(h.W), C.double(h.H)
		says.hole.left, says.hole.top, says.hole.width, says.hole.height = C.double(l.Left), C.double(l.Top), C.double(l.Width), C.double(l.Height)
	}
	C.acctsSigninSay(native, says)
	for _, s := range []*C.char{says.title, says.detail, says.time, says.strip, says.show} {
		C.free(unsafe.Pointer(s))
	}
	if w.tick != nil {
		w.tick.Stop()
		w.tick = nil
	}
	if t.Counting && t.Fill > 0 {
		w.tick = time.AfterFunc(time.Second, func() { w.with(w.write) })
	}
}

func (w *macSignin) show() {
	w.with(func(native unsafe.Pointer) { C.acctsSigninShow(native) })
}

func (w *macSignin) events() <-chan string { return w.happen }

func (w *macSignin) close() {
	w.with(func(native unsafe.Pointer) {
		w.native = nil
		if w.tick != nil {
			w.tick.Stop()
		}
		C.acctsSigninClose(native)
	})
	w.forget()
}
