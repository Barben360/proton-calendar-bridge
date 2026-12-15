//go:build darwin && cgo

#import <Cocoa/Cocoa.h>

extern void pcbAppReopened(void);
extern void pcbAppQuit(void);

@interface PCBAppEvents : NSObject
@end

@implementation PCBAppEvents
- (void)reopen:(NSAppleEventDescriptor *)event withReplyEvent:(NSAppleEventDescriptor *)reply {
    pcbAppReopened();
}
- (void)quit:(NSAppleEventDescriptor *)event withReplyEvent:(NSAppleEventDescriptor *)reply {
    pcbAppQuit();
}
@end

// The manager does not retain its handlers.
static PCBAppEvents *appEvents = nil;

void pcbWatchApp(void) {
    if (appEvents != nil) {
        return;
    }
    appEvents = [[PCBAppEvents alloc] init];
    NSAppleEventManager *m = [NSAppleEventManager sharedAppleEventManager];
    [m setEventHandler:appEvents
           andSelector:@selector(reopen:withReplyEvent:)
         forEventClass:kCoreEventClass
            andEventID:kAEReopenApplication];
    [m setEventHandler:appEvents
           andSelector:@selector(quit:withReplyEvent:)
         forEventClass:kCoreEventClass
            andEventID:kAEQuitApplication];
}

bool pcbHasWindowServer(void) {
    CFDictionaryRef session = CGSessionCopyCurrentDictionary();
    if (session == NULL) {
        return false;
    }
    CFRelease(session);
    return true;
}

void pcbShowAlert(const char *title, const char *text) {
    CFStringRef t = CFStringCreateWithCString(NULL, title, kCFStringEncodingUTF8);
    CFStringRef b = CFStringCreateWithCString(NULL, text, kCFStringEncodingUTF8);
    if (t != NULL && b != NULL) {
        CFOptionFlags response;
        CFUserNotificationDisplayAlert(0, kCFUserNotificationStopAlertLevel, NULL, NULL, NULL, t, b, NULL, NULL, NULL, &response);
    }
    if (t != NULL) {
        CFRelease(t);
    }
    if (b != NULL) {
        CFRelease(b);
    }
}
