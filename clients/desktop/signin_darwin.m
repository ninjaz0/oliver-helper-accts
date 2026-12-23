//go:build darwin && cgo

// Shows OpenAI's sign-in page. Nothing of it is written to the disk, and the page
// has no way to call this program. A bar above it says what is going on.
#import <AppKit/AppKit.h>
#import <WebKit/WebKit.h>
#include "signin_darwin.h"
#include "_cgo_export.h"

static void onMain(void (^block)(void)) {
	if ([NSThread isMainThread]) {
		block();
	} else {
		dispatch_sync(dispatch_get_main_queue(), block);
	}
}

// An app without a menu bar gets no shortcuts for editing by itself.
@interface AcctsSigninPanel : NSWindow
@end

@implementation AcctsSigninPanel
- (BOOL)performKeyEquivalent:(NSEvent *)event {
	NSEventModifierFlags held = event.modifierFlags & (NSEventModifierFlagCommand | NSEventModifierFlagShift | NSEventModifierFlagOption | NSEventModifierFlagControl);
	if (held == NSEventModifierFlagCommand) {
		NSString *key = event.charactersIgnoringModifiers.lowercaseString;
		if ([key isEqualToString:@"w"]) {
			[self performClose:nil];
			return YES;
		}
		NSString *action = @{@"x" : @"cut:", @"c" : @"copy:", @"v" : @"paste:", @"a" : @"selectAll:", @"z" : @"undo:"}[key];
		if (action != nil && [NSApp sendAction:NSSelectorFromString(action) to:nil from:self]) {
			return YES;
		}
	}
	return [super performKeyEquivalent:event];
}
@end

@interface AcctsSignin : NSObject <NSWindowDelegate, WKNavigationDelegate, WKUIDelegate>
@property uintptr_t handle;
@property(strong) NSWindow *window;
@property(strong) WKWebView *web;
@property(strong) NSURL *link;
@property(strong) NSTextField *step;
@property(strong) NSTextField *note;
@property(strong) NSStackView *tools;
@end

@implementation AcctsSignin

- (void)tell:(NSString *)event {
	acctsSigninEvent(self.handle, (char *)event.UTF8String);
}

- (void)tool:(NSButton *)sender {
	[self tell:sender.identifier];
}

- (NSButton *)button:(NSString *)title event:(NSString *)event {
	NSButton *b = [NSButton buttonWithTitle:title target:self action:@selector(tool:)];
	b.identifier = event;
	b.controlSize = NSControlSizeSmall;
	b.font = [NSFont systemFontOfSize:[NSFont systemFontSizeForControlSize:NSControlSizeSmall]];
	return b;
}

- (instancetype)initWithLink:(NSURL *)link agent:(NSString *)agent handle:(uintptr_t)handle {
	if ((self = [super init]) == nil) {
		return nil;
	}
	_handle = handle;
	_link = link;

	WKWebViewConfiguration *cfg = [WKWebViewConfiguration new];
	cfg.websiteDataStore = [WKWebsiteDataStore nonPersistentDataStore];
	cfg.applicationNameForUserAgent = agent;
	_web = [[WKWebView alloc] initWithFrame:NSZeroRect configuration:cfg];
	_web.navigationDelegate = self;
	_web.UIDelegate = self;

	_step = [NSTextField labelWithString:@"正在打开登录页"];
	_step.font = [NSFont systemFontOfSize:13 weight:NSFontWeightSemibold];
	_step.lineBreakMode = NSLineBreakByTruncatingTail;
	_note = [NSTextField wrappingLabelWithString:@""];
	_note.font = [NSFont systemFontOfSize:12];
	_note.textColor = NSColor.secondaryLabelColor;
	_note.selectable = NO;
	_tools = [NSStackView stackViewWithViews:@[
		[self button:@"复制邮箱" event:@"email"], [self button:@"复制密码" event:@"password"],
		[self button:@"复制两步码" event:@"code"], [self button:@"改用浏览器" event:@"browser"]
	]];
	_tools.spacing = 6;
	NSStackView *bar = [NSStackView stackViewWithViews:@[ _step, _note, _tools ]];
	bar.orientation = NSUserInterfaceLayoutOrientationVertical;
	bar.alignment = NSLayoutAttributeLeading;
	bar.spacing = 6;
	bar.edgeInsets = NSEdgeInsetsMake(10, 14, 10, 14);
	[bar setHuggingPriority:NSLayoutPriorityRequired forOrientation:NSLayoutConstraintOrientationVertical];
	NSBox *line = [NSBox new];
	line.boxType = NSBoxSeparator;

	NSView *content = [NSView new];
	for (NSView *v in @[ bar, line, _web ]) {
		v.translatesAutoresizingMaskIntoConstraints = NO;
		[content addSubview:v];
		[v.leadingAnchor constraintEqualToAnchor:content.leadingAnchor].active = YES;
		[v.trailingAnchor constraintEqualToAnchor:content.trailingAnchor].active = YES;
	}
	[NSLayoutConstraint activateConstraints:@[
		[bar.topAnchor constraintEqualToAnchor:content.topAnchor],
		[line.topAnchor constraintEqualToAnchor:bar.bottomAnchor],
		[line.heightAnchor constraintEqualToConstant:1],
		[_web.topAnchor constraintEqualToAnchor:line.bottomAnchor],
		[_web.bottomAnchor constraintEqualToAnchor:content.bottomAnchor],
		[_step.trailingAnchor constraintLessThanOrEqualToAnchor:bar.trailingAnchor constant:-14],
		[_note.trailingAnchor constraintLessThanOrEqualToAnchor:bar.trailingAnchor constant:-14],
	]];
	// A long text must not make the window wider.
	for (NSTextField *text in @[ _step, _note ]) {
		[text setContentCompressionResistancePriority:NSLayoutPriorityDefaultLow forOrientation:NSLayoutConstraintOrientationHorizontal];
	}

	NSRect room = (NSScreen.mainScreen ?: NSScreen.screens.firstObject).visibleFrame;
	NSRect frame = NSMakeRect(0, 0, 520, MIN(820, room.size.height - 40));
	_window = [[AcctsSigninPanel alloc] initWithContentRect:frame
	                                              styleMask:NSWindowStyleMaskTitled | NSWindowStyleMaskClosable | NSWindowStyleMaskMiniaturizable | NSWindowStyleMaskResizable
	                                                backing:NSBackingStoreBuffered
	                                                  defer:NO];
	_window.title = @"登录 ChatGPT 账号";
	_window.releasedWhenClosed = NO;
	_window.tabbingMode = NSWindowTabbingModeDisallowed;
	_window.contentMinSize = NSMakeSize(420, 480);
	_window.contentView = content;
	_window.delegate = self;
	[_window setContentSize:frame.size];
	[_window center];
	[_web loadRequest:[NSURLRequest requestWithURL:link]];
	return self;
}

- (void)show {
	[NSApp activateIgnoringOtherApps:YES];
	if (self.window.miniaturized) {
		[self.window deminiaturize:nil];
	}
	[self.window makeKeyAndOrderFront:nil];
}

- (void)letGo {
	self.window.delegate = nil;
	self.window = nil;
	self.web.navigationDelegate = nil;
	self.web.UIDelegate = nil;
	[self.web stopLoading];
	[self.web removeFromSuperview];
	self.web = nil;
}

- (void)end {
	NSWindow *w = self.window;
	[self letGo];
	[w close];
}

- (void)windowWillClose:(NSNotification *)note {
	[self letGo];
	[self tell:@"closed"];
}

// ---------- the page ----------

- (void)webView:(WKWebView *)web decidePolicyForNavigationAction:(WKNavigationAction *)action decisionHandler:(void (^)(WKNavigationActionPolicy))decide {
	NSString *scheme = action.request.URL.scheme.lowercaseString ?: @"";
	decide([@[ @"https", @"http", @"about", @"data", @"blob" ] containsObject:scheme] ? WKNavigationActionPolicyAllow : WKNavigationActionPolicyCancel);
}

// Links that want a window of their own, say the terms of use.
- (WKWebView *)webView:(WKWebView *)web createWebViewWithConfiguration:(WKWebViewConfiguration *)cfg forNavigationAction:(WKNavigationAction *)action windowFeatures:(WKWindowFeatures *)features {
	NSURL *u = action.request.URL;
	if ([u.scheme.lowercaseString isEqualToString:@"https"]) {
		[NSWorkspace.sharedWorkspace openURL:u];
	}
	return nil;
}

- (void)webView:(WKWebView *)web didFailProvisionalNavigation:(WKNavigation *)navigation withError:(NSError *)error {
	// Another page took over, or this app stopped it.
	if (error.code == NSURLErrorCancelled || [error.domain isEqualToString:@"WebKitErrorDomain"]) {
		return;
	}
	self.step.stringValue = @"打不开登录页，正在重试";
	self.note.stringValue = [@"请检查网络或代理。" stringByAppendingString:error.localizedDescription ?: @""];
	NSURL *again = error.userInfo[NSURLErrorFailingURLErrorKey] ?: self.link;
	__weak AcctsSignin *weak = self;
	dispatch_after(dispatch_time(DISPATCH_TIME_NOW, 3 * NSEC_PER_SEC), dispatch_get_main_queue(), ^{
		[weak.web loadRequest:[NSURLRequest requestWithURL:again]];
	});
}

- (void)webViewWebContentProcessDidTerminate:(WKWebView *)web {
	[web reload];
}

- (void)eval:(NSString *)script call:(uint64_t)call {
	uintptr_t handle = self.handle;
	WKWebView *web = self.web;
	if (web == nil) {
		acctsSigninResult(handle, call, "", "", "the window is closed");
		return;
	}
	[web evaluateJavaScript:script
	      completionHandler:^(id value, NSError *error) {
		      NSURL *u = web.URL;
		      NSString *port = u.port != nil ? [NSString stringWithFormat:@":%@", u.port] : @"";
		      NSString *origin = u.host != nil ? [NSString stringWithFormat:@"%@://%@%@", u.scheme, u.host, port] : @"";
		      NSString *text = [value isKindOfClass:[NSString class]] ? value : @"";
		      NSString *problem = error != nil ? (error.localizedDescription ?: @"the script failed") : @"";
		      acctsSigninResult(handle, call, (char *)text.UTF8String, (char *)origin.UTF8String, (char *)problem.UTF8String);
	      }];
}
@end

void *acctsSigninOpen(const char *link, const char *agent, uintptr_t handle) {
	NSURL *url = [NSURL URLWithString:@(link)];
	NSString *name = @(agent);
	if (url == nil) {
		return NULL;
	}
	__block void *out = NULL;
	onMain(^{
		AcctsSignin *s = [[AcctsSignin alloc] initWithLink:url agent:name handle:handle];
		[s show];
		out = (void *)CFBridgingRetain(s);
	});
	return out;
}

void acctsSigninEval(void *window, uint64_t call, const char *script) {
	AcctsSignin *s = (__bridge AcctsSignin *)window;
	NSString *text = @(script);
	dispatch_async(dispatch_get_main_queue(), ^{
		[s eval:text call:call];
	});
}

void acctsSigninLoad(void *window, const char *link) {
	AcctsSignin *s = (__bridge AcctsSignin *)window;
	NSURL *url = [NSURL URLWithString:@(link)];
	dispatch_async(dispatch_get_main_queue(), ^{
		if (url != nil) {
			[s.web loadRequest:[NSURLRequest requestWithURL:url]];
		}
	});
}

void acctsSigninSay(void *window, const char *step, const char *note, int ask) {
	AcctsSignin *s = (__bridge AcctsSignin *)window;
	NSString *first = @(step), *second = @(note);
	dispatch_async(dispatch_get_main_queue(), ^{
		s.step.stringValue = first;
		s.step.textColor = ask ? NSColor.systemOrangeColor : NSColor.labelColor;
		s.note.stringValue = second;
	});
}

void acctsSigninShow(void *window) {
	AcctsSignin *s = (__bridge AcctsSignin *)window;
	dispatch_async(dispatch_get_main_queue(), ^{
		[s show];
	});
}

// The caller must not use the window after this.
void acctsSigninClose(void *window) {
	AcctsSignin *s = CFBridgingRelease(window);
	dispatch_async(dispatch_get_main_queue(), ^{
		[s end];
	});
}
