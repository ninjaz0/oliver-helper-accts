// The sign-in window of macOS, see signin_darwin.m.
#pragma once // cgo includes it a second time
#include <stdint.h>

void *acctsSigninOpen(const char *link, const char *agent, uintptr_t handle);
void acctsSigninEval(void *window, uint64_t call, const char *script);
void acctsSigninLoad(void *window, const char *link);

// What the cover says, see coverSays in signin_paint.go.
typedef struct {
	const char *title, *detail, *time, *strip, *show;
	double fill; // of the bar, negative without one
	int counting, urgent, alert;
	// The part of the page that shows through the cover, and the window for it
	// without its title bar. All of it is empty otherwise.
	struct {
		double x, y, w, h;    // on the page
		double left, top;     // in the window
		double width, height; // of the window
	} hole;
} AcctsSays;

void acctsSigninSay(void *window, AcctsSays says);
void acctsSigninShow(void *window);
void acctsSigninClose(void *window);
