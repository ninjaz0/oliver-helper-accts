//go:build darwin && cgo

package main

/*
#cgo LDFLAGS: -framework ServiceManagement -framework UserNotifications
#import <AppKit/AppKit.h>
#import <UserNotifications/UserNotifications.h>
static void notifyIntervention(void) {
 @autoreleasepool {
 if (!NSBundle.mainBundle.bundleIdentifier) return;
 dispatch_semaphore_t done=dispatch_semaphore_create(0);
 UNUserNotificationCenter *center=[UNUserNotificationCenter currentNotificationCenter];
 [center getNotificationSettingsWithCompletionHandler:^(UNNotificationSettings *settings){
 if (settings.authorizationStatus!=UNAuthorizationStatusAuthorized) {dispatch_semaphore_signal(done);return;}
 UNMutableNotificationContent *content=[UNMutableNotificationContent new];
 content.title=@"Oliver ACCTS";
 content.body=@"托管需要处理，请打开 Oliver ACCTS 查看。";
 UNNotificationRequest *r=[UNNotificationRequest requestWithIdentifier:@"accts-intervention" content:content trigger:nil];
 [center addNotificationRequest:r withCompletionHandler:^(NSError *e){dispatch_semaphore_signal(done);}];
 }];
 dispatch_semaphore_wait(done,dispatch_time(DISPATCH_TIME_NOW,3*NSEC_PER_SEC));
 }
}
#import <ServiceManagement/ServiceManagement.h>
#import <CoreServices/CoreServices.h>
static int agentService(int op) {
 @autoreleasepool {
 if (@available(macOS 13.0,*)) {
 SMAppService *s=[SMAppService agentServiceWithPlistName:@"com.oliver.accts.agent.plist"];
 if (!s) return 3;
 switch(op) {
 case 1:return [s registerAndReturnError:nil];
 case 2:return [s unregisterAndReturnError:nil];
 case 3:dispatch_async(dispatch_get_main_queue(),^{[SMAppService openSystemSettingsLoginItems];});return 1;
 default:return (int)s.status;
 }
 }
 return -1;
 }
}
static int userTermination(void){
 NSAppleEventDescriptor *e=NSAppleEventManager.sharedAppleEventManager.currentAppleEvent;
 switch([e paramDescriptorForKeyword:kAEQuitReason].enumCodeValue){
 case kAEReallyLogOut:case kAELogOut:case kAEShutDown:case kAERestart:case kAEQuitAll:return 0;
 }
 return e.eventID==kAEQuitApplication || NSApp.currentEvent.type==NSEventTypeKeyDown || NSApp.currentEvent.type==NSEventTypeLeftMouseUp;
}
*/
import "C"

func userQuitEvent() bool      { return C.userTermination() != 0 }
func nativeService(op int) int { return int(C.agentService(C.int(op))) }

func notifyIntervention() { C.notifyIntervention() }
