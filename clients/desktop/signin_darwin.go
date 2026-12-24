//go:build darwin && cgo

package main

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework AppKit -framework WebKit
#include <stdlib.h>
#include "signin_darwin.h"
*/
import "C"

import (
	"context"
	"errors"
	"sync"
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
	step, note, show := C.CString(s.Step), C.CString(s.Note), C.CString(s.Show)
	defer C.free(unsafe.Pointer(step))
	defer C.free(unsafe.Pointer(note))
	defer C.free(unsafe.Pointer(show))
	w.with(func(native unsafe.Pointer) { C.acctsSigninSay(native, step, note, show) })
}

func (w *macSignin) show() {
	w.with(func(native unsafe.Pointer) { C.acctsSigninShow(native) })
}

func (w *macSignin) events() <-chan string { return w.happen }

func (w *macSignin) close() {
	w.with(func(native unsafe.Pointer) {
		w.native = nil
		C.acctsSigninClose(native)
	})
	w.forget()
}
