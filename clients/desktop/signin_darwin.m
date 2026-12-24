//go:build darwin && cgo

// Shows OpenAI's sign-in page. Nothing of it is written to the disk, and the page
// has no way to call this program. A bar above it says what is going on.
#import <AppKit/AppKit.h>
#import <QuartzCore/QuartzCore.h>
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
@property(weak) NSView *coveredPage; // the page while it is covered
@end

@implementation AcctsSigninPanel
// No key may reach a covered page: one that is typed into a password makes that
// wrong. AppKit gives it the focus by itself, for example when the window opens.
- (BOOL)makeFirstResponder:(NSResponder *)to {
	if (self.coveredPage != nil && [to isKindOfClass:NSView.class] && [(NSView *)to isDescendantOf:self.coveredPage]) {
		return NO;
	}
	return [super makeFirstResponder:to];
}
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

// The colours are those of the client, see coverTheme in signin_paint.go.
#define CANVAS tint(0xF4F6F9, 0x111318)
#define INK tint(0x11141A, 0xEEF1F6)
#define SOFT tint(0x4B5565, 0xA9B2C2)
#define WARN tint(0x92400E, 0xFBBF24)

// Sizes, the same as there. The title bar is a part of the canvas.
static const CGFloat TitleBar = 28, Side = 24, MarkSize = 40, SmallMark = 24, Gap = 14, CoverWidth = 380, CoverHeight = 140;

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
@property BOOL over;
@end

@implementation AcctsButton
- (NSSize)intrinsicContentSize {
	BOOL small = self.controlSize == NSControlSizeSmall;
	NSSize s = [self.title sizeWithAttributes:@{NSFontAttributeName : self.font}];
	return NSMakeSize(ceil(s.width) + (small ? 20 : 28), small ? 28 : 36);
}
- (void)updateTrackingAreas {
	[super updateTrackingAreas];
	for (NSTrackingArea *a in self.trackingAreas.copy) {
		[self removeTrackingArea:a];
	}
	[self addTrackingArea:[[NSTrackingArea alloc] initWithRect:self.bounds options:NSTrackingMouseEnteredAndExited | NSTrackingActiveInKeyWindow owner:self userInfo:nil]];
}
- (void)mouseEntered:(NSEvent *)event {
	self.over = YES;
	self.needsDisplay = YES;
}
- (void)mouseExited:(NSEvent *)event {
	self.over = NO;
	self.needsDisplay = YES;
}
- (void)drawRect:(NSRect)dirty {
	NSColor *fill, *edge = tint(0xE9EBEF, 0x1F2126);
	if (self.primary) {
		fill = self.highlighted ? tint(0x1E40AF, 0x1E40AF) : self.over ? tint(0x1D4ED8, 0x1D4ED8) : tint(0x2563EB, 0x2563EB);
	} else {
		fill = self.highlighted ? tint(0xE2E6EE, 0x292E3A) : self.over ? tint(0xECEFF4, 0x20242E) : tint(0xFFFFFF, 0x191C24);
	}
	NSBezierPath *shape = [NSBezierPath bezierPathWithRoundedRect:NSInsetRect(self.bounds, 0.5, 0.5) xRadius:9.5 yRadius:9.5];
	[fill setFill];
	[shape fill];
	if (!self.primary) {
		[edge setStroke];
		[shape stroke];
	}
	NSDictionary *style = @{NSFontAttributeName : self.font, NSForegroundColorAttributeName : self.primary ? NSColor.whiteColor : INK};
	NSSize s = [self.title sizeWithAttributes:style];
	[self.title drawAtPoint:NSMakePoint((self.bounds.size.width - s.width) / 2, (self.bounds.size.height - s.height) / 2) withAttributes:style];
}
- (void)drawFocusRingMask {
	[[NSBezierPath bezierPathWithRoundedRect:self.bounds xRadius:10 yRadius:10] fill];
}
- (NSRect)focusRingMaskBounds {
	return self.bounds;
}
@end

// The mark of this program, see i-brand in icons.svg, or a warning in its place.
@interface AcctsMark : NSView
@property(nonatomic) BOOL alert;
@end

@implementation AcctsMark
- (BOOL)isFlipped {
	return YES;
}
- (void)setAlert:(BOOL)alert {
	_alert = alert;
	self.needsDisplay = YES;
}
- (void)drawRect:(NSRect)dirty {
	CGFloat k = self.bounds.size.width / 64;
	NSBezierPath *tile = [NSBezierPath bezierPathWithRoundedRect:self.bounds xRadius:15 * k yRadius:15 * k];
	[(self.alert ? tint(0xEEE6E1, 0x322B1A) : tint(0x18181B, 0x2A2F3A)) setFill];
	[tile fill];
	if (self.alert) {
		[WARN setFill];
		[[NSBezierPath bezierPathWithRoundedRect:NSMakeRect(29.4 * k, 17.4 * k, 5.2 * k, 20.2 * k) xRadius:2.6 * k yRadius:2.6 * k] fill];
		[[NSBezierPath bezierPathWithOvalInRect:NSMakeRect(28.8 * k, 40.8 * k, 6.4 * k, 6.4 * k)] fill];
		return;
	}
	NSBezierPath *ring = [NSBezierPath bezierPathWithOvalInRect:NSMakeRect(14 * k, 22 * k, 20 * k, 20 * k)];
	ring.lineWidth = 6 * k;
	[NSColor.whiteColor setStroke];
	[ring stroke];
	[tint(0x3B82F6, 0x3B82F6) setFill];
	[[NSBezierPath bezierPathWithOvalInRect:NSMakeRect(40 * k, 26.5 * k, 11 * k, 11 * k)] fill];
}
@end

// A plain area with round ends. Its layer does the work, so that it can slide.
@interface AcctsBlock : NSView
@property(nonatomic, strong) NSColor *color;
@end

@implementation AcctsBlock
- (instancetype)initWithFrame:(NSRect)frame {
	if ((self = [super initWithFrame:frame]) != nil) {
		self.wantsLayer = YES;
	}
	return self;
}
- (void)setColor:(NSColor *)color {
	_color = color;
	self.needsDisplay = YES;
}
- (BOOL)wantsUpdateLayer {
	return YES;
}
- (void)updateLayer {
	self.layer.backgroundColor = self.color.CGColor;
	self.layer.cornerRadius = self.bounds.size.height / 2;
}
@end

@interface AcctsMeter : NSView
@property(strong) AcctsBlock *track;
@property(strong) AcctsBlock *bar;
@property double value;
@end

@implementation AcctsMeter
- (instancetype)initWithFrame:(NSRect)frame {
	if ((self = [super initWithFrame:frame]) != nil) {
		_track = [[AcctsBlock alloc] initWithFrame:self.bounds];
		_track.color = tint(0xE2E6EE, 0x292E3A);
		_bar = [[AcctsBlock alloc] initWithFrame:NSZeroRect];
		[self addSubview:_track];
		[self addSubview:_bar];
	}
	return self;
}
- (void)show:(double)value urgent:(BOOL)urgent slide:(BOOL)slide {
	NSSize s = self.bounds.size;
	NSRect to = NSMakeRect(0, 0, MAX(s.width * MIN(value, 1), s.height), s.height);
	self.track.frame = self.bounds;
	self.bar.hidden = value <= 0;
	self.bar.color = urgent ? tint(0xB45309, 0xFBBF24) : tint(0x2563EB, 0x2563EB);
	if (value == self.value && NSEqualRects(to, self.bar.frame)) {
		return;
	}
	self.value = value;
	if (!slide || NSWorkspace.sharedWorkspace.accessibilityDisplayShouldReduceMotion) {
		self.bar.frame = to;
		return;
	}
	[NSAnimationContext runAnimationGroup:^(NSAnimationContext *context) {
		context.duration = 0.22;
		context.timingFunction = [CAMediaTimingFunction functionWithControlPoints:0.2:0:0:1];
		self.bar.animator.frame = to;
	}
	                    completionHandler:nil];
}
@end

// A canvas, with things placed by hand as on Windows.
@interface AcctsCanvas : NSView
@end

@implementation AcctsCanvas
- (BOOL)isFlipped {
	return YES;
}
- (void)drawRect:(NSRect)dirty {
	[CANVAS setFill];
	NSRectFill(dirty);
}
// line puts a text into the middle of its line.
- (void)line:(NSTextField *)text x:(CGFloat)x y:(CGFloat)y width:(CGFloat)width height:(CGFloat)height {
	CGFloat own = ceil(text.intrinsicContentSize.height);
	text.frame = NSMakeRect(x, y + floor((height - own) / 2), width, own);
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

// The cover says what goes on, over the page. It can have a hole: nothing is
// painted there, and clicks go to the page below.
@interface AcctsCover : AcctsCanvas
@property(strong) AcctsMark *mark;
@property(strong) NSTextField *title;
@property(strong) NSTextField *clock;
@property(strong) NSTextField *detail;
@property(strong) AcctsMeter *meter;
@property(nonatomic, copy) NSArray<NSView *> *buttons; // from the right
@property(nonatomic) NSRect hole;
@end

@implementation AcctsCover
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
	[CANVAS setFill];
	[path fill];
}
- (NSView *)hitTest:(NSPoint)point {
	NSPoint at = [self convertPoint:point fromView:self.superview];
	return !NSIsEmptyRect(self.hole) && NSPointInRect(at, self.hole) ? nil : [super hitTest:point];
}
- (void)setButtons:(NSArray<NSView *> *)buttons {
	for (NSView *b in _buttons) {
		[b removeFromSuperview];
	}
	_buttons = [buttons copy];
	for (NSView *b in _buttons) {
		[self addSubview:b];
	}
	self.needsLayout = YES;
}
- (void)layout {
	[super layout];
	NSSize s = self.bounds.size;
	CGFloat left = Side + MarkSize + Gap, right = s.width - Side, y = TitleBar;
	self.mark.frame = NSMakeRect(Side, y + 18, MarkSize, MarkSize);
	CGFloat top = !self.detail.hidden ? 17 : self.meter.hidden ? 27 : 19;
	[self line:self.title x:left - 2 y:y + top width:right - left - (self.clock.hidden ? 0 : 76) + 2 height:22];
	[self line:self.clock x:right - 80 y:y + top + 1 width:82 height:20];
	self.detail.frame = NSMakeRect(left - 2, y + 40, right - left + 4, 40);
	NSRect meter = NSMakeRect(left, y + 50, right - left, 6);
	if (!NSEqualRects(meter, self.meter.frame)) {
		self.meter.frame = meter;
		double value = self.meter.value;
		self.meter.value = -1;
		[self.meter show:value urgent:NO slide:NO];
	}
	for (NSView *b in self.buttons) {
		NSSize own = b.intrinsicContentSize;
		b.frame = NSMakeRect(right - own.width, s.height - 20 - own.height, own.width, own.height);
		right -= own.width + 8;
	}
}
@end

// The strip lies above the page, when there is something to do on it.
@interface AcctsStrip : AcctsCanvas
@property(strong) AcctsMark *mark;
@property(strong) NSTextField *text;
@property(copy) NSArray<NSView *> *tools;
@property BOOL open; // the tools show
@end

@implementation AcctsStrip
- (CGFloat)textHeight:(CGFloat)width {
	NSSize s = [self.text sizeThatFits:NSMakeSize(width - (Side + SmallMark + Gap) - Side, 1000)];
	return MAX(ceil(s.height), SmallMark);
}
- (CGFloat)heightFor:(CGFloat)width {
	return TitleBar + 4 + [self textHeight:width] + 16 + (self.open ? 28 + 12 : 0);
}
- (void)layout {
	[super layout];
	CGFloat width = self.bounds.size.width, left = Side + SmallMark + Gap, y = TitleBar + 4, high = [self textHeight:width];
	self.mark.frame = NSMakeRect(Side, y, SmallMark, SmallMark);
	NSSize own = [self.text sizeThatFits:NSMakeSize(width - left - Side, 1000)];
	self.text.frame = NSMakeRect(left - 2, y + floor((high - ceil(own.height)) / 2), width - left - Side + 4, ceil(own.height));
	for (NSView *b in self.tools) {
		NSSize size = b.intrinsicContentSize;
		b.hidden = !self.open;
		b.frame = NSMakeRect(left, y + high + 12, size.width, size.height);
		left += size.width + 8;
	}
}
@end

// The page keeps its size while the window is small. It lies under the cover in
// the same window, so for the page nothing changes: WebKit goes by the window.
@interface AcctsStage : NSView
@property(strong) NSView *page;
@property(strong) AcctsStrip *bar;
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
	CGFloat top = [self.bar heightFor:s.width];
	self.bar.frame = NSMakeRect(0, 0, s.width, top);
	self.page.frame = NSMakeRect(0, top, s.width, MAX(s.height - top, 0));
}
@end

@interface AcctsSignin : NSObject <NSWindowDelegate, WKNavigationDelegate, WKUIDelegate>
@property uintptr_t handle;
@property(strong) AcctsSigninPanel *window;
@property(strong) WKWebView *web;
@property(strong) NSURL *link;
@property(strong) AcctsStage *stage;
@property NSUInteger loads; // counts the pages that this app has asked for
@property(strong) NSString *showing;
@property NSSize holeSize;
@property BOOL counted; // the bar showed the time that is left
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

- (NSTextField *)label:(CGFloat)size weight:(NSFontWeight)weight color:(NSColor *)color wraps:(BOOL)wraps {
	NSTextField *t = wraps ? [NSTextField wrappingLabelWithString:@""] : [NSTextField labelWithString:@""];
	t.font = [NSFont systemFontOfSize:size weight:weight];
	t.textColor = color;
	t.selectable = NO;
	return t;
}

- (AcctsCover *)makeCover {
	AcctsCover *c = [AcctsCover new];
	c.mark = [AcctsMark new];
	c.title = [self label:15 weight:NSFontWeightSemibold color:INK wraps:NO];
	c.clock = [self label:13 weight:NSFontWeightRegular color:SOFT wraps:NO];
	c.clock.font = [NSFont monospacedDigitSystemFontOfSize:13 weight:NSFontWeightRegular];
	c.clock.alignment = NSTextAlignmentRight;
	c.detail = [self label:13 weight:NSFontWeightRegular color:SOFT wraps:YES];
	c.meter = [[AcctsMeter alloc] initWithFrame:NSZeroRect];
	for (NSView *v in @[ c.mark, c.title, c.clock, c.detail, c.meter ]) {
		[c addSubview:v];
	}
	return c;
}

- (AcctsStrip *)makeStrip {
	AcctsStrip *b = [AcctsStrip new];
	b.mark = [AcctsMark new];
	b.text = [self label:15 weight:NSFontWeightSemibold color:INK wraps:YES];
	b.tools = @[
		[self button:@"复制邮箱" event:@"email" small:YES primary:NO], [self button:@"复制密码" event:@"password" small:YES primary:NO],
		[self button:@"复制两步码" event:@"code" small:YES primary:NO], [self button:@"改用浏览器" event:@"browser" small:YES primary:NO]
	];
	for (NSView *v in [@[ b.mark, b.text ] arrayByAddingObjectsFromArray:b.tools]) {
		[b addSubview:v];
	}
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
	_web = [[AcctsPage alloc] initWithFrame:NSZeroRect configuration:cfg];
	_web.navigationDelegate = self;
	_web.UIDelegate = self;

	NSRect room = (NSScreen.mainScreen ?: NSScreen.screens.firstObject).visibleFrame;
	_stage = [[AcctsStage alloc] initWithFrame:NSMakeRect(0, 0, CoverWidth, TitleBar + CoverHeight)];
	_stage.page = _web;
	_stage.bar = [self makeStrip];
	_stage.cover = [self makeCover];
	_stage.pageSize = NSMakeSize(520, MIN(760, room.size.height - 120));
	_stage.covered = YES;
	for (NSView *v in @[ _web, _stage.bar, _stage.cover ]) { // the cover is on top
		v.translatesAutoresizingMaskIntoConstraints = YES;
		[_stage addSubview:v];
	}

	_window = [[AcctsSigninPanel alloc] initWithContentRect:_stage.frame
	                                              styleMask:NSWindowStyleMaskTitled | NSWindowStyleMaskClosable | NSWindowStyleMaskMiniaturizable | NSWindowStyleMaskFullSizeContentView
	                                                backing:NSBackingStoreBuffered
	                                                  defer:NO];
	_window.title = @"登录 ChatGPT 账号"; // for the menu of windows and screen readers
	_window.titleVisibility = NSWindowTitleHidden;
	_window.titlebarAppearsTransparent = YES;
	_window.backgroundColor = CANVAS;
	_window.releasedWhenClosed = NO;
	_window.tabbingMode = NSWindowTabbingModeDisallowed;
	_window.contentView = _stage;
	_window.delegate = self;
	_window.autorecalculatesKeyViewLoop = NO;
	_window.coveredPage = _web;
	[_window center];
	[self show:@"" title:@"正在登录" detail:@"" time:@"" strip:@"" fill:0 counting:NO urgent:NO alert:NO part:NSZeroRect hole:NSZeroRect size:NSZeroSize];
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
- (void)show:(NSString *)what
       title:(NSString *)title
      detail:(NSString *)detail
        time:(NSString *)time
       strip:(NSString *)strip
        fill:(double)fill
    counting:(BOOL)counting
      urgent:(BOOL)urgent
       alert:(BOOL)alert
        part:(NSRect)part
        hole:(NSRect)hole
        size:(NSSize)holeWindow {
	BOOL open = [what isEqualToString:@"hole"];
	BOOL late = [what isEqualToString:@"late"], failed = [what isEqualToString:@"failed"];
	BOOL paused = [what isEqualToString:@"paused"]; // like the cover, with only "取消"
	BOOL covered = late || failed || paused || open || what.length == 0;
	AcctsCover *c = self.stage.cover;
	AcctsStrip *b = self.stage.bar;
	b.text.stringValue = strip;
	b.open = [what isEqualToString:@"page"];
	b.needsLayout = YES;
	c.mark.alert = alert;
	c.title.stringValue = title;
	c.detail.stringValue = detail;
	c.detail.hidden = detail.length == 0;
	c.clock.stringValue = time;
	c.clock.hidden = time.length == 0;
	c.clock.textColor = urgent ? WARN : SOFT;
	// The bar slides from step to step. The time that is left just is what it is.
	BOOL slide = !counting && !self.counted && !c.meter.hidden && fill >= c.meter.value;
	c.meter.hidden = fill < 0;
	self.counted = counting;
	if (fill >= 0) {
		[c.meter show:fill urgent:urgent slide:slide];
	}
	c.needsLayout = YES;
	self.stage.needsLayout = YES;
	// The page moves below the cover, so that its part lies in the hole.
	hole.origin.y += TitleBar;
	c.hole = open ? hole : NSZeroRect;
	self.stage.pageOrigin = open ? NSMakePoint(hole.origin.x - part.origin.x, hole.origin.y - part.origin.y) : NSZeroPoint;
	if ([what isEqualToString:self.showing] && NSEqualSizes(self.holeSize, holeWindow)) {
		return;
	}
	self.showing = what;
	self.holeSize = holeWindow;
	NSButton *cancel = [self button:@"取消" event:@"cancel" small:NO primary:NO];
	if (late) {
		c.buttons = @[ [self button:@"重试" event:@"retry" small:NO primary:YES], cancel ];
	} else if (failed) {
		c.buttons = @[ [self button:@"重试" event:@"retry" small:NO primary:YES], [self button:@"改用浏览器" event:@"browser" small:NO primary:NO] ];
	} else {
		c.buttons = @[ cancel ];
	}
	// From one button to the next, and never into the page below.
	[c.buttons enumerateObjectsUsingBlock:^(NSView *b, NSUInteger i, BOOL *stop) {
		b.nextKeyView = c.buttons[(i + 1) % c.buttons.count];
	}];
	self.window.coveredPage = covered && !open ? self.web : nil; // a click into the hole needs the focus
	self.stage.covered = covered;
	NSWindowStyleMask style = NSWindowStyleMaskTitled | NSWindowStyleMaskClosable | NSWindowStyleMaskMiniaturizable | NSWindowStyleMaskFullSizeContentView;
	self.window.styleMask = covered ? style : style | NSWindowStyleMaskResizable;
	NSSize size = open ? NSMakeSize(holeWindow.width, TitleBar + holeWindow.height) : covered ? NSMakeSize(CoverWidth, TitleBar + CoverHeight) : NSMakeSize(self.stage.pageSize.width, self.stage.pageSize.height + [b heightFor:self.stage.pageSize.width]);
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

void acctsSigninSay(void *window, AcctsSays says) {
	AcctsSignin *s = (__bridge AcctsSignin *)window;
	NSString *title = @(says.title), *detail = @(says.detail), *time = @(says.time), *strip = @(says.strip), *what = @(says.show);
	double fill = says.fill;
	NSRect part = NSMakeRect(says.hole.x, says.hole.y, says.hole.w, says.hole.h), hole = NSMakeRect(says.hole.left, says.hole.top, says.hole.w, says.hole.h);
	NSSize size = NSMakeSize(says.hole.width, says.hole.height);
	BOOL counting = says.counting != 0, urgent = says.urgent != 0, alert = says.alert != 0;
	dispatch_async(dispatch_get_main_queue(), ^{
		if (s.window != nil) {
			[s show:what title:title detail:detail time:time strip:strip fill:fill counting:counting urgent:urgent alert:alert part:part hole:hole size:size];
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
