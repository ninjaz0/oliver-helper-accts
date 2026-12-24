// The sign-in window of macOS, see signin_darwin.m.
#include <stdint.h>

void *acctsSigninOpen(const char *link, const char *agent, uintptr_t handle);
void acctsSigninEval(void *window, uint64_t call, const char *script);
void acctsSigninLoad(void *window, const char *link);
// A part of the page that shows through the cover, and the window for it. All of
// it is empty otherwise.
typedef struct {
	double x, y, w, h;         // on the page
	double left, top;          // in the window
	double width, height;      // of the window
} AcctsHole;

void acctsSigninSay(void *window, const char *title, const char *detail, const char *bar, const char *show, double share, int urgent, AcctsHole hole);
void acctsSigninShow(void *window);
void acctsSigninClose(void *window);
