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
#include <stdlib.h>

static int bundledAgentReady(const char *appPath,const char *name) {
 NSString *label=[NSString stringWithUTF8String:name];
 @autoreleasepool {
   NSURL *app=[NSURL fileURLWithPath:[NSString stringWithUTF8String:appPath] isDirectory:YES];
   NSURL *plist=[app URLByAppendingPathComponent:[NSString stringWithFormat:@"Contents/Library/LaunchAgents/%@.plist",label]];
   NSDictionary *job=[NSDictionary dictionaryWithContentsOfURL:plist error:nil];
   NSString *program=@"Contents/Helpers/accts-agent";
   NSURL *helper=[app URLByAppendingPathComponent:program];
   NSNumber *regular=nil;
   return [job[@"Label"] isEqual:label] &&
          [job[@"BundleProgram"] isEqual:program] &&
          [helper getResourceValue:&regular forKey:NSURLIsRegularFileKey error:nil] && regular.boolValue &&
          [NSFileManager.defaultManager isExecutableFileAtPath:helper.path];
 }
}

static int agentService(int op,const char *name) {
 @autoreleasepool {
 if (@available(macOS 13.0,*)) {
 SMAppService *s=[SMAppService agentServiceWithPlistName:[NSString stringWithFormat:@"%s.plist",name]];
 if (!s) return 3;
 switch(op) {
 case 4:return (int)SMAppService.mainAppService.status;
 case 1:return [s registerAndReturnError:nil];
 case 2:return [s unregisterAndReturnError:nil];
 case 5:{
  __block int ok=0;
  dispatch_semaphore_t done=dispatch_semaphore_create(0);
  [s unregisterWithCompletionHandler:^(NSError *e){ok=(e==nil);dispatch_semaphore_signal(done);}];
  dispatch_semaphore_wait(done,dispatch_time(DISPATCH_TIME_NOW,10*NSEC_PER_SEC));
  return ok || s.status!=SMAppServiceStatusEnabled;
 }
 case 3:dispatch_async(dispatch_get_main_queue(),^{[SMAppService openSystemSettingsLoginItems];});return 1;
 default:return (int)s.status;
 }
 }
 return -1;
 }
}
static int systemTermination(void){
 NSAppleEventDescriptor *e=NSAppleEventManager.sharedAppleEventManager.currentAppleEvent;
 switch([e paramDescriptorForKeyword:kAEQuitReason].enumCodeValue){
 case kAEReallyLogOut:case kAELogOut:case kAEShutDown:case kAERestart:case kAEQuitAll:return 1;
 }
 return 0;
}
static int userTermination(void){
 NSAppleEventDescriptor *e=NSAppleEventManager.sharedAppleEventManager.currentAppleEvent;
 if(systemTermination())return 0;
 return e.eventID==kAEQuitApplication || NSApp.currentEvent.type==NSEventTypeKeyDown || NSApp.currentEvent.type==NSEventTypeLeftMouseUp;
}
*/
import "C"

import (
	"unsafe"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

func bundledAgentReady(app string) bool {
	path := C.CString(app)
	defer C.free(unsafe.Pointer(path))
	name := C.CString(agent.BundleID + ".agent")
	defer C.free(unsafe.Pointer(name))
	return C.bundledAgentReady(path, name) != 0
}

func userQuitEvent() bool  { return C.userTermination() != 0 }
func systemEndEvent() bool { return C.systemTermination() != 0 }
func nativeService(op int) int {
	name := C.CString(agent.BundleID + ".agent")
	defer C.free(unsafe.Pointer(name))
	return int(C.agentService(C.int(op), name))
}

func notifyIntervention() { C.notifyIntervention() }
