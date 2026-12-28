// Menu bar UI for Context Badge (AppKit). The logic lives in Go; this file only draws the menu, forwards
// clicks (goMenuAction), shows the helper's Color Rules page in a window (WebKit) and wraps the macOS
// login-item API (SMAppService, macOS 13+).
#import <Cocoa/Cocoa.h>
#import <ServiceManagement/ServiceManagement.h>
#import <WebKit/WebKit.h>

extern void goMenuAction(int tag);
extern void goAppReady(void);
extern int goAutoUpdateOn(void);

enum { A_REFRESH = 0, A_TOGGLE = 1, A_EDIT = 2, A_LOGIN = 3, A_UNINSTALL = 4, A_QUIT = 5, A_LOG = 6, A_UPDATE = 7 };

static NSString *gVersion;

// Menu bar glyph: a small pill with a dot and a line, like the badge itself. Template image, so it follows
// the menu bar's light/dark appearance.
static NSImage *menuIcon(void) {
    NSImage *img = [NSImage imageWithSize:NSMakeSize(22, 16) flipped:NO drawingHandler:^BOOL(NSRect r) {
        [[NSColor blackColor] set];
        NSBezierPath *pill = [NSBezierPath bezierPathWithRoundedRect:NSMakeRect(1.75, 3.25, 18.5, 9.5)
                                                             xRadius:4.75 yRadius:4.75];
        pill.lineWidth = 1.5;
        [pill stroke];
        [[NSBezierPath bezierPathWithOvalInRect:NSMakeRect(4.6, 5.6, 4.8, 4.8)] fill];
        NSBezierPath *text = [NSBezierPath bezierPath];
        [text moveToPoint:NSMakePoint(11.8, 8)];
        [text lineToPoint:NSMakePoint(16.6, 8)];
        text.lineWidth = 1.6;
        text.lineCapStyle = NSLineCapStyleRound;
        [text stroke];
        return YES;
    }];
    img.template = YES;
    img.accessibilityDescription = @"Context Badge";
    return img;
}

// The app has no menu bar of its own, but this menu's shortcuts still work in its window:
// ⌘X ⌘C ⌘V ⌘A ⌘Z in the fields, ⌘W to close.
static NSMenu *shortcutsMenu(void) {
    NSMenu *bar = [NSMenu new], *app = [NSMenu new], *edit = [[NSMenu alloc] initWithTitle:@"Edit"];
    [bar addItemWithTitle:@"" action:nil keyEquivalent:@""].submenu = app;
    [app addItemWithTitle:@"Close Window" action:@selector(performClose:) keyEquivalent:@"w"];
    [bar addItemWithTitle:@"Edit" action:nil keyEquivalent:@""].submenu = edit;
    [edit addItemWithTitle:@"Undo" action:@selector(undo:) keyEquivalent:@"z"];
    [edit addItemWithTitle:@"Redo" action:@selector(redo:) keyEquivalent:@"Z"];
    [edit addItemWithTitle:@"Cut" action:@selector(cut:) keyEquivalent:@"x"];
    [edit addItemWithTitle:@"Copy" action:@selector(copy:) keyEquivalent:@"c"];
    [edit addItemWithTitle:@"Paste" action:@selector(paste:) keyEquivalent:@"v"];
    [edit addItemWithTitle:@"Select All" action:@selector(selectAll:) keyEquivalent:@"a"];
    return bar;
}

// A window showing one of the helper's pages (Color Rules). The page posts {height} to fit the window to
// itself (the window shows once it has, so it never jumps) and {close: true} to close it.
@interface CBPageWindow : NSObject <WKScriptMessageHandler, WKNavigationDelegate>
@property(strong) NSWindow *window;
@property(strong) WKWebView *web;
@end

@implementation CBPageWindow
- (instancetype)init {
    if (!(self = [super init])) return nil;
    WKWebViewConfiguration *cfg = [WKWebViewConfiguration new];
    cfg.websiteDataStore = [WKWebsiteDataStore nonPersistentDataStore]; // the page keeps nothing
    [cfg.userContentController addScriptMessageHandler:self name:@"ctx"];
    self.window = [[NSWindow alloc] initWithContentRect:NSMakeRect(0, 0, 460, 360)
                                              styleMask:NSWindowStyleMaskTitled | NSWindowStyleMaskClosable
                                                backing:NSBackingStoreBuffered
                                                  defer:YES];
    self.window.releasedWhenClosed = NO;
    self.window.collectionBehavior = NSWindowCollectionBehaviorMoveToActiveSpace;
    self.web = [[WKWebView alloc] initWithFrame:self.window.contentView.bounds configuration:cfg];
    self.web.navigationDelegate = self;
    self.window.contentView = self.web;
    return self;
}
- (void)load:(NSURL *)url title:(NSString *)title {
    self.window.title = title;
    [self.web loadRequest:[NSURLRequest requestWithURL:url]];
    if (self.window.visible) [self show]; // already open: bring it forward (the page reloads in it)
}
- (void)show {
    if (!self.window.visible) [self.window center];
    [NSApp activateIgnoringOtherApps:YES];
    [self.window makeKeyAndOrderFront:nil];
    [self.window makeFirstResponder:self.web];
}
- (void)userContentController:(WKUserContentController *)ucc didReceiveScriptMessage:(WKScriptMessage *)message {
    if (![message.body isKindOfClass:NSDictionary.class]) return;
    NSDictionary *m = message.body;
    if ([m[@"close"] boolValue]) {
        [self.window close];
    } else if ([m[@"height"] isKindOfClass:NSNumber.class]) {
        NSRect frame = self.window.frame;
        NSRect content = [self.window contentRectForFrameRect:frame];
        content.size.height = MIN(MAX([m[@"height"] doubleValue], 120), 800);
        NSRect fitted = [self.window frameRectForContentRect:content];
        fitted.origin.y = NSMaxY(frame) - fitted.size.height; // keep the top edge where it is
        [self.window setFrame:fitted display:YES];
        if (!self.window.visible) [self show];
    }
}
- (void)webView:(WKWebView *)web didFinishNavigation:(WKNavigation *)nav {
    if (!self.window.visible) [self show]; // a page that doesn't post its height
}
- (void)webView:(WKWebView *)web didFailProvisionalNavigation:(WKNavigation *)nav withError:(NSError *)error {
    NSLog(@"page: %@", error);
    NSString *html = [NSString stringWithFormat:
        @"<p style='font:13px -apple-system;padding:16px'>Couldn't open this page: %@</p>", error.localizedDescription];
    [self.web loadHTMLString:html baseURL:nil];
}
@end

static CBPageWindow *gPage;

void showWebWindow(const char *url, const char *title) {
    NSURL *u = [NSURL URLWithString:[NSString stringWithUTF8String:url]];
    NSString *t = [NSString stringWithUTF8String:title];
    dispatch_async(dispatch_get_main_queue(), ^{
        if (!gPage) gPage = [CBPageWindow new];
        [gPage load:u title:t];
    });
}

@interface CBDelegate : NSObject <NSApplicationDelegate, NSMenuDelegate>
@property(strong) NSStatusItem *item;
@property(strong) NSMenuItem *line1, *line2, *toggle, *login, *update;
@end

@implementation CBDelegate
- (NSMenuItem *)add:(NSMenu *)m title:(NSString *)t tag:(NSInteger)tag key:(NSString *)k {
    NSMenuItem *i = [[NSMenuItem alloc] initWithTitle:t action:@selector(act:) keyEquivalent:k];
    i.target = self;
    i.tag = tag;
    [m addItem:i];
    return i;
}
- (NSMenuItem *)info:(NSMenu *)m {
    NSMenuItem *i = [[NSMenuItem alloc] initWithTitle:@"" action:nil keyEquivalent:@""];
    i.enabled = NO;
    [m addItem:i];
    return i;
}
- (void)applicationDidFinishLaunching:(NSNotification *)n {
    self.item = [[NSStatusBar systemStatusBar] statusItemWithLength:NSSquareStatusItemLength];
    self.item.button.image = menuIcon();
    self.item.button.toolTip = @"Context Badge";

    NSMenu *m = [[NSMenu alloc] init];
    m.autoenablesItems = NO;
    m.delegate = self;
    NSMenuItem *title = [self info:m];
    NSMutableAttributedString *name = [[NSMutableAttributedString alloc] initWithString:@"Context Badge"
        attributes:@{NSFontAttributeName: [NSFont boldSystemFontOfSize:13]}];
    [name appendAttributedString:[[NSAttributedString alloc] initWithString:[@" " stringByAppendingString:gVersion]
        attributes:@{NSFontAttributeName: [NSFont menuFontOfSize:13]}]];
    title.attributedTitle = name;
    self.line1 = [self info:m];
    self.line2 = [self info:m];
    self.line1.title = @"Starting…";
    self.line2.hidden = YES;
    [m addItem:[NSMenuItem separatorItem]];
    self.toggle = [self add:m title:@"Pause Badge" tag:A_TOGGLE key:@""];
    [self add:m title:@"Color Rules…" tag:A_EDIT key:@","];
    [self add:m title:@"Show Log" tag:A_LOG key:@""];
    [m addItem:[NSMenuItem separatorItem]];
    self.login = [self add:m title:@"Open at Login" tag:A_LOGIN key:@""];
    self.update = [self add:m title:@"Update Automatically" tag:A_UPDATE key:@""];
    self.update.toolTip = @"Checks GitHub every few hours and installs new versions of Context Badge";
    [self add:m title:@"Uninstall…" tag:A_UNINSTALL key:@""];
    [m addItem:[NSMenuItem separatorItem]];
    [self add:m title:@"Quit Context Badge" tag:A_QUIT key:@"q"];
    self.item.menu = m;
    NSApp.mainMenu = shortcutsMenu();

    goAppReady();
}
// Opened again while it runs (Finder, Spotlight), e.g. because its icon is hidden behind the notch:
// show the Color Rules window, so the app visibly answers.
- (BOOL)applicationShouldHandleReopen:(NSApplication *)app hasVisibleWindows:(BOOL)visible {
    goMenuAction(A_EDIT);
    return NO;
}
- (void)menuWillOpen:(NSMenu *)menu {
    SMAppServiceStatus s = SMAppService.mainAppService.status;
    self.login.state = s == SMAppServiceStatusEnabled ? NSControlStateValueOn : NSControlStateValueOff;
    self.login.title = s == SMAppServiceStatusRequiresApproval ? @"Open at Login (approve in System Settings)"
                                                               : @"Open at Login";
    self.update.state = goAutoUpdateOn() ? NSControlStateValueOn : NSControlStateValueOff;
    goMenuAction(A_REFRESH);
}
- (void)act:(NSMenuItem *)sender {
    goMenuAction((int)sender.tag);
}
@end

static CBDelegate *gDelegate;

void runApp(const char *version) {
    @autoreleasepool {
        gVersion = [NSString stringWithUTF8String:version];
        NSApplication *app = [NSApplication sharedApplication];
        [app setActivationPolicy:NSApplicationActivationPolicyAccessory]; // no Dock icon
        gDelegate = [CBDelegate new];
        app.delegate = gDelegate;
        [app run];
    }
}

void setStatus(const char *l1, const char *l2, int paused) {
    NSString *a = [NSString stringWithUTF8String:l1], *b = [NSString stringWithUTF8String:l2];
    dispatch_async(dispatch_get_main_queue(), ^{
        gDelegate.line1.title = a;
        gDelegate.line2.title = b;
        gDelegate.line2.hidden = b.length == 0;
        gDelegate.toggle.title = paused ? @"Resume Badge" : @"Pause Badge";
        gDelegate.item.button.appearsDisabled = paused;
    });
}

// 0 not registered, 1 enabled, 2 requires approval, 3 not found
int loginItemStatus(void) { return (int)SMAppService.mainAppService.status; }

int setLoginItem(int on) {
    NSError *e = nil;
    BOOL ok = on ? [SMAppService.mainAppService registerAndReturnError:&e]
                 : [SMAppService.mainAppService unregisterAndReturnError:&e];
    if (!ok) NSLog(@"login item: %@", e);
    return ok;
}

void openLoginItemsSettings(void) { [SMAppService openSystemSettingsLoginItems]; }

// Returns 1 for the default button.
int ask(const char *title, const char *text, const char *yes, const char *no) {
    NSAlert *a = [NSAlert new];
    a.messageText = [NSString stringWithUTF8String:title];
    a.informativeText = [NSString stringWithUTF8String:text];
    [a addButtonWithTitle:[NSString stringWithUTF8String:yes]];
    if (no[0]) [a addButtonWithTitle:[NSString stringWithUTF8String:no]];
    [NSApp activateIgnoringOtherApps:YES];
    return [a runModal] == NSAlertFirstButtonReturn;
}

const char *bundlePath(void) { return NSBundle.mainBundle.bundlePath.fileSystemRepresentation; }

// Copy the app into /Applications, open the copy and quit this one. Returns 0 on failure.
int moveToApplications(void) {
    NSString *src = NSBundle.mainBundle.bundlePath;
    NSString *dst = [@"/Applications" stringByAppendingPathComponent:src.lastPathComponent];
    NSFileManager *fm = NSFileManager.defaultManager;
    NSError *e = nil;
    if ([fm fileExistsAtPath:dst]) [fm trashItemAtURL:[NSURL fileURLWithPath:dst] resultingItemURL:nil error:nil];
    if (![fm copyItemAtPath:src toPath:dst error:&e]) {
        NSLog(@"move to Applications: %@", e);
        return 0;
    }
    NSWorkspaceOpenConfiguration *cfg = [NSWorkspaceOpenConfiguration configuration];
    cfg.createsNewApplicationInstance = YES;
    [[NSWorkspace sharedWorkspace] openApplicationAtURL:[NSURL fileURLWithPath:dst] configuration:cfg
        completionHandler:^(NSRunningApplication *app, NSError *err) {
            dispatch_async(dispatch_get_main_queue(), ^{ [NSApp terminate:nil]; });
        }];
    return 1;
}

void trashSelfAndQuit(void) {
    [[NSWorkspace sharedWorkspace] recycleURLs:@[ NSBundle.mainBundle.bundleURL ]
        completionHandler:^(NSDictionary *m, NSError *e) {
            dispatch_async(dispatch_get_main_queue(), ^{ [NSApp terminate:nil]; });
        }];
}

void quitApp(void) { dispatch_async(dispatch_get_main_queue(), ^{ [NSApp terminate:nil]; }); }
