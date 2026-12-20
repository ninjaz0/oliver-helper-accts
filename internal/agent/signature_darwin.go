//go:build darwin && cgo

package agent

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework Security -framework Foundation
#import <Foundation/Foundation.h>
#import <Security/Security.h>
#include <sys/un.h>
#include <sys/socket.h>
static int trustedPeer(int fd,int server) {
 @autoreleasepool {
 SecCodeRef self=NULL,peer=NULL;
 CFDictionaryRef info=NULL;
 SecRequirementRef req=NULL;
 if(SecCodeCopySelf(0,&self)!=0) return 0;
 OSStatus result=SecCodeCopySigningInformation(self,kSecCSSigningInformation,&info);
 CFRelease(self);
 if(result!=0) return 0;
 NSDictionary *signature=CFBridgingRelease(info);
 NSString *team=signature[(__bridge NSString*)kSecCodeInfoTeamIdentifier];
 if(!team.length) return 1; // Local development / ad-hoc signatures only.
 audit_token_t token;
 socklen_t size=sizeof(token);
 if(getsockopt(fd,SOL_LOCAL,LOCAL_PEERTOKEN,&token,&size)!=0 || size!=sizeof(token)) return 0;
 NSDictionary *guest=@{(__bridge NSString*)kSecGuestAttributeAudit:[NSData dataWithBytes:&token length:size]};
 if(SecCodeCopyGuestWithAttributes(NULL,(__bridge CFDictionaryRef)guest,0,&peer)!=0) return 0;
 NSString *rule=[NSString stringWithFormat:@"anchor apple generic and certificate leaf[subject.OU] = \"%@\" and identifier \"%@\"",team,server?@"com.oliver.accts.agent":@"com.oliver.accts"];
 result=SecRequirementCreateWithString((__bridge CFStringRef)rule,0,&req);
 if(!result){ result=SecCodeCheckValidity(peer,0,req); CFRelease(req); }
 CFRelease(peer);
 return result==0;
 }
}
*/
import "C"
import (
	"errors"
	"net"
)

func verifyPeerSignature(conn *net.UnixConn, server bool) error {
	raw, err := conn.SyscallConn()
	if err != nil {
		return err
	}
	var role C.int
	if server {
		role = 1
	}
	ok := false
	if err := raw.Control(func(fd uintptr) { ok = C.trustedPeer(C.int(fd), role) != 0 }); err != nil {
		return err
	}
	if !ok {
		return errors.New("无法确认本机应用签名")
	}
	return nil
}
