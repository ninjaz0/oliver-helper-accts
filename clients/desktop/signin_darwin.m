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

// The colours are those of the client, see web/tokens.css.
static NSColor *tint(uint32_t light, uint32_t dark) {
	return [NSColor colorWithName:nil
	              dynamicProvider:^NSColor *(NSAppearance *look) {
		              BOOL night = [[look bestMatchFromAppearancesWithNames:@[ NSAppearanceNameAqua, NSAppearanceNameDarkAqua ]] isEqualToString:NSAppearanceNameDarkAqua];
		              uint32_t v = night ? dark : light;
		              return [NSColor colorWithSRGBRed:((v >> 16) & 255) / 255.0 green:((v >> 8) & 255) / 255.0 blue:(v & 255) / 255.0 alpha:1];
	              }];
}

@interface AcctsButton : NSButton
@property BOOL primary;
@end

@implementation AcctsButton
- (NSSize)intrinsicContentSize {
	NSSize s = [self.attributedTitle size];
	BOOL small = self.controlSize == NSControlSizeSmall;
	return NSMakeSize(ceil(s.width) + (small ? 20 : 28), small ? 28 : 34);
}
- (void)drawRect:(NSRect)dirty {
	NSBezierPath *shape = [NSBezierPath bezierPathWithRoundedRect:NSInsetRect(self.bounds, 0.5, 0.5) xRadius:9 yRadius:9];
	NSColor *fill = self.primary ? tint(0x2563EB, 0x2563EB) : tint(0xFFFFFF, 0x20242E);
	[(self.highlighted ? [fill blendedColorWithFraction:0.12 ofColor:NSColor.blackColor] ?: fill : fill) setFill];
	[shape fill];
	if (!self.primary) {
		[tint(0xDDE2EA, 0x363C49) setStroke];
		[shape stroke];
	}
	NSDictionary *style = @{NSFontAttributeName : self.font, NSForegroundColorAttributeName : self.primary ? NSColor.whiteColor : tint(0x11141A, 0xEEF1F6)};
	NSSize s = [self.title sizeWithAttributes:style];
	[self.title drawAtPoint:NSMakePoint((self.bounds.size.width - s.width) / 2, (self.bounds.size.height - s.height) / 2) withAttributes:style];
}
- (void)drawFocusRingMask {
	[[NSBezierPath bezierPathWithRoundedRect:self.bounds xRadius:9 yRadius:9] fill];
}
- (NSRect)focusRingMaskBounds {
	return self.bounds;
}
@end

// The first click counts, even if another app was in front.
@interface AcctsPage : WKWebView
@end

@implementation AcctsPage
- (BOOL)acceptsFirstMouse:(NSEvent *)event {
	return YES;
}
@end

// The cover paints everything but the hole, and leaves clicks in there to the
// page below.
@interface AcctsCover : NSView
@property(strong) NSColor *color;
@property(nonatomic) NSRect hole;
@end

@implementation AcctsCover
- (BOOL)isFlipped {
	return YES;
}
- (void)setHole:(NSRect)hole {
	_hole = hole;
	self.needsDisplay = YES;
}
- (void)drawRect:(NSRect)dirty {
	NSBezierPath *path = [NSBezierPath bezierPathWithRect:self.bounds];
	if (!NSIsEmptyRect(self.hole)) {
		[path appendBezierPathWithRect:self.hole];
		path.windingRule = NSWindingRuleEvenOdd;
	}
	[self.color setFill];
	[path fill];
}
- (NSView *)hitTest:(NSPoint)point {
	NSPoint at = [self convertPoint:point fromView:self.superview];
	return !NSIsEmptyRect(self.hole) && NSPointInRect(at, self.hole) ? nil : [super hitTest:point];
}
@end

// The page keeps its size while the window is small. It lies under the cover in
// the same window, so for the page nothing changes: WebKit goes by the window.
@interface AcctsStage : NSView
@property(strong) NSView *page;
@property(strong) NSView *bar;
@property(strong) AcctsCover *cover;
@property NSSize pageSize;
@property NSPoint pageOrigin; // while it is covered
@property BOOL covered;
@end

@implementation AcctsStage
- (BOOL)isFlipped {
	return YES;
}
- (void)layout {
	[super layout];
	NSSize s = self.bounds.size;
	self.cover.hidden = !self.covered;
	self.bar.hidden = self.covered;
	if (self.covered) {
		self.page.frame = NSMakeRect(self.pageOrigin.x, self.pageOrigin.y, self.pageSize.width, self.pageSize.height);
		self.cover.frame = self.bounds;
		return;
	}
	CGFloat top = [self barHeight:s.width];
	self.bar.frame = NSMakeRect(0, 0, s.width, top);
	self.page.frame = NSMakeRect(0, top, s.width, MAX(s.height - top, 0));
}
- (CGFloat)barHeight:(CGFloat)width {
	self.bar.frame = NSMakeRect(0, 0, width, 100);
	[self.bar layoutSubtreeIfNeeded];
	return ceil(self.bar.fittingSize.height);
}
@end

// The ring of a countdown, like the one beside the two-step code in the client.
@interface AcctsRing : NSView
@property(nonatomic) double share;
@property(nonatomic) BOOL urgent;
@end

@implementation AcctsRing
- (NSSize)intrinsicContentSize {
	return NSMakeSize(28, 28);
}
- (void)drawRect:(NSRect)dirty {
	const CGFloat line = 2.4;
	NSPoint mid = NSMakePoint(NSMidX(self.bounds), NSMidY(self.bounds));
	CGFloat r = MIN(self.bounds.size.width, self.bounds.size.height) / 2 - line / 2;
	NSBezierPath *track = [NSBezierPath bezierPath];
	[track appendBezierPathWithArcWithCenter:mid radius:r startAngle:0 endAngle:360];
	track.lineWidth = line;
	[tint(0xDDE2EA, 0x363C49) setStroke];
	[track stroke];
	if (self.share <= 0) {
		return;
	}
	NSBezierPath *arc = [NSBezierPath bezierPath];
	[arc appendBezierPathWithArcWithCenter:mid radius:r startAngle:90 endAngle:90 - 360 * self.share clockwise:YES];
	arc.lineWidth = line;
	arc.lineCapStyle = NSLineCapStyleRound;
	[(self.urgent ? tint(0x92400E, 0xFBBF24) : tint(0x2563EB, 0x2563EB)) setStroke];
	[arc stroke];
}
@end

@interface AcctsSignin : NSObject <NSWindowDelegate, WKNavigationDelegate, WKUIDelegate>
@property uintptr_t handle;
@property(strong) NSWindow *window;
@property(strong) WKWebView *web;
@property(strong) NSURL *link;
@property(strong) NSTextField *step;
@property(strong) NSStackView *tools;
@property(strong) AcctsStage *stage;
@property(strong) NSProgressIndicator *busy;
@property(strong) NSImageView *alert;
@property(strong) AcctsRing *ring;
@property NSUInteger loads; // counts the pages that this app has asked for
@property(strong) NSTextField *title;
@property(strong) NSTextField *detail;
@property(strong) NSStackView *actions;
@property(strong) NSString *showing;
@property NSSize holeSize;
@end

@implementation AcctsSignin

- (void)tell:(NSString *)event {
	acctsSigninEvent(self.handle, (char *)event.UTF8String);
}

- (void)tool:(NSButton *)sender {
	[self tell:sender.identifier];
}

- (NSButton *)button:(NSString *)title event:(NSString *)event small:(BOOL)small primary:(BOOL)primary {
	AcctsButton *b = [AcctsButton new];
	b.bordered = NO;
	b.primary = primary;
	b.controlSize = small ? NSControlSizeSmall : NSControlSizeRegular;
	b.font = [NSFont systemFontOfSize:small ? 12 : 13 weight:NSFontWeightMedium];
	b.title = title;
	b.target = self;
	b.action = @selector(tool:);
	b.identifier = event;
	if (primary) {
		b.keyEquivalent = @"\r";
	}
	return b;
}

- (NSTextField *)label:(CGFloat)size weight:(NSFontWeight)weight color:(NSColor *)color {
	NSTextField *t = [NSTextField wrappingLabelWithString:@""];
	t.font = [NSFont systemFontOfSize:size weight:weight];
	t.textColor = color;
	t.selectable = NO;
	[t setContentCompressionResistancePriority:NSLayoutPriorityDefaultLow forOrientation:NSLayoutConstraintOrientationHorizontal];
	return t;
}

- (NSBox *)plate:(NSColor *)color {
	NSBox *b = [NSBox new];
	b.boxType = NSBoxCustom;
	b.borderWidth = 0;
	b.contentViewMargins = NSZeroSize;
	b.fillColor = color;
	return b;
}

- (void)fill:(NSBox *)box with:(NSView *)inside insets:(NSEdgeInsets)in {
	inside.translatesAutoresizingMaskIntoConstraints = NO;
	[box.contentView addSubview:inside];
	[NSLayoutConstraint activateConstraints:@[
		[inside.topAnchor constraintEqualToAnchor:box.contentView.topAnchor constant:in.top],
		[inside.bottomAnchor constraintEqualToAnchor:box.contentView.bottomAnchor constant:-in.bottom],
		[inside.leadingAnchor constraintEqualToAnchor:box.contentView.leadingAnchor constant:in.left],
		[inside.trailingAnchor constraintEqualToAnchor:box.contentView.trailingAnchor constant:-in.right],
	]];
}

// makeCover builds what lies over the page: the step, or why it does not go on.
- (AcctsCover *)makeCover {
	_busy = [NSProgressIndicator new];
	_busy.style = NSProgressIndicatorStyleSpinning;
	_busy.controlSize = NSControlSizeSmall;
	_busy.displayedWhenStopped = NO;
	_alert = [NSImageView imageViewWithImage:[NSImage imageWithSystemSymbolName:@"exclamationmark.circle.fill" accessibilityDescription:nil] ?: [NSImage new]];
	_alert.contentTintColor = tint(0x92400E, 0xFBBF24);
	_ring = [AcctsRing new];
	_title = [self label:15 weight:NSFontWeightSemibold color:tint(0x11141A, 0xEEF1F6)];
	_detail = [self label:13 weight:NSFontWeightRegular color:tint(0x4B5565, 0xA9B2C2)];
	NSStackView *text = [NSStackView stackViewWithViews:@[ _title, _detail ]];
	text.orientation = NSUserInterfaceLayoutOrientationVertical;
	text.alignment = NSLayoutAttributeLeading;
	text.spacing = 3;
	NSStackView *head = [NSStackView stackViewWithViews:@[ _busy, _alert, _ring, text ]];
	head.alignment = NSLayoutAttributeTop;
	head.spacing = 12;
	head.detachesHiddenViews = YES;
	for (NSView *v in @[ _busy, _alert ]) {
		[v.widthAnchor constraintEqualToConstant:18].active = YES;
		[v.heightAnchor constraintEqualToConstant:20].active = YES;
	}
	[_ring.widthAnchor constraintEqualToConstant:28].active = YES;
	[_ring.heightAnchor constraintEqualToConstant:28].active = YES;
	_actions = [NSStackView new];
	_actions.spacing = 8;
	NSView *all = [NSView new];
	for (NSView *v in @[ head, _actions ]) {
		v.translatesAutoresizingMaskIntoConstraints = NO;
		[all addSubview:v];
	}
	[NSLayoutConstraint activateConstraints:@[
		[head.topAnchor constraintEqualToAnchor:all.topAnchor],
		[head.leadingAnchor constraintEqualToAnchor:all.leadingAnchor],
		[head.trailingAnchor constraintLessThanOrEqualToAnchor:all.trailingAnchor],
		[_actions.trailingAnchor constraintEqualToAnchor:all.trailingAnchor],
		[_actions.bottomAnchor constraintEqualToAnchor:all.bottomAnchor],
		[_actions.topAnchor constraintGreaterThanOrEqualToAnchor:head.bottomAnchor constant:8],
	]];
	AcctsCover *cover = [AcctsCover new];
	cover.color = tint(0xFFFFFF, 0x191C24);
	all.translatesAutoresizingMaskIntoConstraints = NO;
	[cover addSubview:all];
	[NSLayoutConstraint activateConstraints:@[
		[all.topAnchor constraintEqualToAnchor:cover.topAnchor constant:24], [all.bottomAnchor constraintEqualToAnchor:cover.bottomAnchor constant:-18],
		[all.leadingAnchor constraintEqualToAnchor:cover.leadingAnchor constant:22], [all.trailingAnchor constraintEqualToAnchor:cover.trailingAnchor constant:-22],
	]];
	return cover;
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
	_web = [[AcctsPage alloc] initWithFrame:NSZeroRect configuration:cfg];
	_web.navigationDelegate = self;
	_web.UIDelegate = self;

	// Above the page, when there is something to do on it.
	_step = [self label:14 weight:NSFontWeightSemibold color:tint(0x92400E, 0xFBBF24)];
	_tools = [NSStackView stackViewWithViews:@[
		[self button:@"复制邮箱" event:@"email" small:YES primary:NO], [self button:@"复制密码" event:@"password" small:YES primary:NO],
		[self button:@"复制两步码" event:@"code" small:YES primary:NO], [self button:@"改用浏览器" event:@"browser" small:YES primary:NO]
	]];
	_tools.spacing = 6;
	NSStackView *lines = [NSStackView stackViewWithViews:@[ _step, _tools ]];
	lines.orientation = NSUserInterfaceLayoutOrientationVertical;
	lines.alignment = NSLayoutAttributeLeading;
	lines.spacing = 10;
	lines.detachesHiddenViews = YES;
	NSBox *bar = [self plate:tint(0xF7ECE6, 0x3A3222)];
	[self fill:bar with:lines insets:NSEdgeInsetsMake(12, 16, 12, 16)];

	NSRect room = (NSScreen.mainScreen ?: NSScreen.screens.firstObject).visibleFrame;
	_stage = [[AcctsStage alloc] initWithFrame:NSMakeRect(0, 0, 380, 168)];
	_stage.page = _web;
	_stage.bar = bar;
	_stage.cover = [self makeCover];
	_stage.pageSize = NSMakeSize(520, MIN(760, room.size.height - 120));
	_stage.covered = YES;
	for (NSView *v in @[ _web, bar, _stage.cover ]) { // the cover is on top
		v.translatesAutoresizingMaskIntoConstraints = YES;
		[_stage addSubview:v];
	}

	_window = [[AcctsSigninPanel alloc] initWithContentRect:_stage.frame
	                                              styleMask:NSWindowStyleMaskTitled | NSWindowStyleMaskClosable | NSWindowStyleMaskMiniaturizable
	                                                backing:NSBackingStoreBuffered
	                                                  defer:NO];
	_window.title = @"登录 ChatGPT 账号";
	_window.releasedWhenClosed = NO;
	_window.tabbingMode = NSWindowTabbingModeDisallowed;
	_window.contentView = _stage;
	_window.delegate = self;
	[_window center];
	[self show:@"" title:@"正在登录" detail:@"正在打开登录页" bar:@"" share:-1 urgent:NO hole:(AcctsHole){0}];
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

// show changes between the cover and the page. The page itself notices nothing but
// the few points that the bar takes from its height.
- (void)show:(NSString *)what title:(NSString *)title detail:(NSString *)detail bar:(NSString *)bar share:(double)share urgent:(BOOL)urgent hole:(AcctsHole)hole {
	BOOL open = [what isEqualToString:@"hole"];
	BOOL late = [what isEqualToString:@"late"];
	BOOL failed = late || [what isEqualToString:@"failed"];
	BOOL covered = failed || open || what.length == 0;
	BOOL counting = !failed && share >= 0;
	self.step.stringValue = bar;
	self.tools.hidden = ![what isEqualToString:@"page"];
	self.title.stringValue = title;
	self.detail.stringValue = detail;
	self.detail.hidden = detail.length == 0;
	self.detail.textColor = urgent ? tint(0x92400E, 0xFBBF24) : tint(0x4B5565, 0xA9B2C2);
	self.alert.hidden = !failed;
	self.busy.hidden = failed || counting || open;
	self.ring.hidden = !counting;
	self.ring.share = share;
	self.ring.urgent = urgent;
	self.ring.needsDisplay = YES;
	if (failed || counting || open) {
		[self.busy stopAnimation:nil];
	} else {
		[self.busy startAnimation:nil];
	}
	self.stage.cover.hole = open ? NSMakeRect(hole.left, hole.top, hole.w, hole.h) : NSZeroRect;
	self.stage.pageOrigin = open ? NSMakePoint(hole.left - hole.x, hole.top - hole.y) : NSZeroPoint;
	self.stage.needsLayout = YES;
	NSSize part = open ? NSMakeSize(hole.w, hole.h) : NSZeroSize;
	if ([what isEqualToString:self.showing] && NSEqualSizes(part, self.holeSize)) {
		return;
	}
	self.showing = what;
	self.holeSize = part;
	NSArray *buttons = late ? @[ [self button:@"取消" event:@"cancel" small:NO primary:NO], [self button:@"重试" event:@"retry" small:NO primary:YES] ]
	                   : failed ? @[ [self button:@"改用浏览器" event:@"browser" small:NO primary:NO], [self button:@"重试" event:@"retry" small:NO primary:YES] ]
	                          : @[ [self button:@"取消" event:@"cancel" small:NO primary:NO] ];
	for (NSView *v in self.actions.arrangedSubviews.copy) {
		[v removeFromSuperview];
	}
	for (NSView *v in buttons) {
		[self.actions addArrangedSubview:v];
	}
	self.stage.covered = covered;
	NSWindowStyleMask style = NSWindowStyleMaskTitled | NSWindowStyleMaskClosable | NSWindowStyleMaskMiniaturizable;
	self.window.styleMask = covered ? style : style | NSWindowStyleMaskResizable;
	NSSize size = open ? NSMakeSize(hole.width, hole.height) : covered ? NSMakeSize(380, 168) : NSMakeSize(self.stage.pageSize.width, self.stage.pageSize.height + [self.stage barHeight:self.stage.pageSize.width]);
	self.window.contentMinSize = covered ? size : NSMakeSize(420, 420);
	// Around the middle of the top edge, and not off the screen.
	NSRect old = self.window.frame, room = (self.window.screen ?: NSScreen.mainScreen).visibleFrame;
	NSRect now = [self.window frameRectForContentRect:NSMakeRect(0, 0, size.width, size.height)];
	now.size.height = MIN(now.size.height, room.size.height);
	now.origin.x = MAX(NSMinX(room), MIN(NSMidX(old) - now.size.width / 2, NSMaxX(room) - now.size.width));
	now.origin.y = MAX(NSMinY(room), NSMaxY(old) - now.size.height);
	[self.window setFrame:now display:YES];
	self.stage.needsLayout = YES;
	[self.window makeFirstResponder:covered ? nil : self.web];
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
	if (self.showing.length == 0) {
		self.detail.stringValue = @"打不开登录页，正在重试";
	}
	NSURL *again = error.userInfo[NSURLErrorFailingURLErrorKey] ?: self.link;
	NSUInteger load = self.loads;
	__weak AcctsSignin *weak = self;
	dispatch_after(dispatch_time(DISPATCH_TIME_NOW, 3 * NSEC_PER_SEC), dispatch_get_main_queue(), ^{
		if (weak.loads == load) { // nobody has started again meanwhile
			[weak.web loadRequest:[NSURLRequest requestWithURL:again]];
		}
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
			s.loads++;
			s.link = url;
			[s.web loadRequest:[NSURLRequest requestWithURL:url]];
		}
	});
}

void acctsSigninSay(void *window, const char *title, const char *detail, const char *bar, const char *show, double share, int urgent, AcctsHole hole) {
	AcctsSignin *s = (__bridge AcctsSignin *)window;
	NSString *first = @(title), *second = @(detail), *third = @(bar), *what = @(show);
	dispatch_async(dispatch_get_main_queue(), ^{
		if (s.window != nil) {
			[s show:what title:first detail:second bar:third share:share urgent:urgent != 0 hole:hole];
		}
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
