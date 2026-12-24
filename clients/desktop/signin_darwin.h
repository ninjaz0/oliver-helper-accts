// The sign-in window of macOS, see signin_darwin.m.
#include <stdint.h>

void *acctsSigninOpen(const char *link, const char *agent, uintptr_t handle);
void acctsSigninEval(void *window, uint64_t call, const char *script);
void acctsSigninLoad(void *window, const char *link);
void acctsSigninSay(void *window, const char *title, const char *detail, const char *bar, const char *show, double share, int urgent);
void acctsSigninShow(void *window);
void acctsSigninClose(void *window);
