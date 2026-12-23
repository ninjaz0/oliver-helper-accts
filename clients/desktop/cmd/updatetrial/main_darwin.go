//go:build darwin && cgo

// Command updatetrial is a throwaway application that replaces itself the way
// Oliver ACCTS is going to, to find out what macOS does with an application that
// has no Apple signature. It has its own name, bundle identifier and folder and
// never looks at the data of Oliver ACCTS. trial.sh builds, runs and removes it.
package main

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework Foundation -framework ServiceManagement -framework UserNotifications
#import <Foundation/Foundation.h>
#import <ServiceManagement/ServiceManagement.h>
#import <UserNotifications/UserNotifications.h>
static int service(int op, char *why, int size) {
 @autoreleasepool {
  SMAppService *s=[SMAppService agentServiceWithPlistName:[NSString stringWithFormat:@"%s.plist",why]];
  __block NSError *e=nil;
  __block BOOL ok=YES;
  why[0]=0;
  if (op==1) ok=[s registerAndReturnError:&e];
  if (op==2) ok=[s unregisterAndReturnError:&e];
  if (op==3) {
   dispatch_semaphore_t done=dispatch_semaphore_create(0);
   [s unregisterWithCompletionHandler:^(NSError *x){e=x;ok=x==nil;dispatch_semaphore_signal(done);}];
   if (dispatch_semaphore_wait(done,dispatch_time(DISPATCH_TIME_NOW,10*NSEC_PER_SEC))) {ok=NO;}
  }
  if (!ok) snprintf(why,size,"%s",e.description.UTF8String);
  return op==0 ? (int)s.status : ok;
 }
}
static int notifications(void) {
 @autoreleasepool {
  __block int status=-1;
  dispatch_semaphore_t done=dispatch_semaphore_create(0);
  [[UNUserNotificationCenter currentNotificationCenter] getNotificationSettingsWithCompletionHandler:^(UNNotificationSettings *s){status=(int)s.authorizationStatus;dispatch_semaphore_signal(done);}];
  dispatch_semaphore_wait(done,dispatch_time(DISPATCH_TIME_NOW,3*NSEC_PER_SEC));
  return status;
 }
}
static int askNotifications(void) {
 @autoreleasepool {
  __block int ok=0;
  dispatch_semaphore_t done=dispatch_semaphore_create(0);
  [[UNUserNotificationCenter currentNotificationCenter] requestAuthorizationWithOptions:UNAuthorizationOptionAlert completionHandler:^(BOOL granted,NSError *e){ok=granted;dispatch_semaphore_signal(done);}];
  dispatch_semaphore_wait(done,dispatch_time(DISPATCH_TIME_NOW,60*NSEC_PER_SEC));
  return ok;
 }
}
*/
import "C"

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Set by trial.sh. Each run has a label of its own: macOS remembers the last one.
var version, root, label = "0", "", ""

type line struct {
	Time, Version, Step, Result string
}

func report(step, result string) {
	b, _ := json.Marshal(line{time.Now().Format("15:04:05.000"), version, step, result})
	f, err := os.OpenFile(filepath.Join(root, "report.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(b, '\n'))
}

func outcome(err error) string {
	if err == nil {
		return "ok"
	}
	return fmt.Sprintf("FAILED %v", err)
}

func service(op int) (int, string) {
	why := make([]byte, 600)
	copy(why, label)
	n := int(C.service(C.int(op), (*C.char)(unsafe.Pointer(&why[0])), C.int(len(why))))
	text, _, _ := strings.Cut(string(why), "\x00")
	return n, text
}

func bundle() string {
	exe, _ := os.Executable()
	app, _, _ := strings.Cut(exe, ".app/")
	return app + ".app"
}

// agentVersion waits for a heartbeat of the background service newer than now.
func agentVersion() string {
	since := time.Now()
	for time.Since(since) < 12*time.Second {
		p := filepath.Join(root, "agent-version")
		if fi, err := os.Stat(p); err == nil && fi.ModTime().After(since) {
			b, _ := os.ReadFile(p)
			return string(b)
		}
		time.Sleep(200 * time.Millisecond)
	}
	return "none"
}

func main() {
	arg := ""
	if len(os.Args) > 1 {
		arg = os.Args[1]
	}
	switch arg {
	case "agent":
		for {
			_ = os.WriteFile(filepath.Join(root, "agent-version"), []byte(version), 0o600)
			time.Sleep(500 * time.Millisecond)
		}
	case "finish":
		finish(os.Args[2], os.Args[3])
	case "service":
		// One step for service.sh: service <label> status|on|off
		label = os.Args[2]
		n, why := service(map[string]int{"status": 0, "on": 1, "off": 3}[os.Args[3]])
		fmt.Println(n, why)
	case "remove":
		_, why := service(2)
		report("unregister at the end", why)
	default:
		run()
	}
}

func run() {
	app := bundle()
	n, _ := strconv.Atoi(version)
	report("started", app)
	status, _ := service(0)
	report("background service on arrival (1 enabled, 2 needs approval, 0/3 not registered)", strconv.Itoa(status))
	report("notifications (0 never asked, 1 denied, 2 allowed)", strconv.Itoa(int(C.notifications())))
	if _, err := os.Stat(filepath.Join(root, "ask")); n == 1 && err == nil {
		report("asked for notifications", strconv.Itoa(int(C.askNotifications())))
	}
	startService(status == 1)

	next := filepath.Join(root, "v"+strconv.Itoa(n+1), filepath.Base(app))
	if _, err := os.Stat(next); err != nil {
		report("finished", "no further version")
		return
	}
	stage := filepath.Join(filepath.Dir(app), "."+filepath.Base(app)+".staging.app")
	err := copyBundle(next, stage)
	report("write the new bundle next to the installed one", outcome(err))
	if err != nil {
		return
	}
	out, err := exec.Command("/usr/bin/codesign", "--verify", "--deep", "--strict", stage).CombinedOutput()
	report("codesign --verify", outcome(err)+" "+strings.TrimSpace(string(out)))
	if n%2 == 1 {
		_, why := service(2)
		report("unregister before the exchange", why)
	}
	exe, _ := os.Executable()
	cmd := exec.Command(exe, "finish", strconv.Itoa(os.Getpid()), stage)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	report("start the old program as the installer", outcome(cmd.Start()))
}

// inspect is what launchd knows about the service.
func inspect() string {
	out, err := exec.Command("/bin/launchctl", "print", target()).CombinedOutput()
	if err != nil {
		return outcome(err) + " " + strings.TrimSpace(string(out))
	}
	var keep []string
	for l := range strings.Lines(string(out)) {
		l = strings.TrimSpace(l)
		for _, k := range []string{"state =", "program =", "last exit", "runs =", "properties =", "spawn", "LWCR", "job state", "parent bundle", "pid ="} {
			if strings.HasPrefix(l, k) || strings.Contains(l, "LWCR") {
				keep = append(keep, l)
				break
			}
		}
	}
	return strings.Join(keep, " | ")
}

func target() string { return fmt.Sprintf("gui/%d/%s", os.Getuid(), label) }

func launchctl(args ...string) string {
	out, err := exec.Command("/bin/launchctl", args...).CombinedOutput()
	return strings.TrimSpace(outcome(err) + " " + string(out))
}

// startService tries one way after the other until the service of this version
// really runs.
func startService(enabled bool) {
	works := func(way string) bool {
		got := agentVersion()
		report("SERVICE after: "+way, "runs version "+got+" (wanted "+version+")")
		report("launchd", inspect())
		return got == version
	}
	if !enabled {
		ok, why := service(1)
		report("register", strconv.Itoa(ok)+" "+why)
	}
	if works("register") {
		return
	}
	report("kickstart", launchctl("kickstart", "-k", target()))
	if works("kickstart") {
		return
	}
	for _, pause := range []time.Duration{0, 3 * time.Second, 10 * time.Second} {
		ok, why := service(3)
		report("unregister and wait for the answer", strconv.Itoa(ok)+" "+why)
		time.Sleep(pause)
		ok, why = service(1)
		report("register", strconv.Itoa(ok)+" "+why)
		if works(fmt.Sprintf("unregister, %s, register", pause)) {
			return
		}
	}
	_, why := service(3)
	report("unregister", why)
	report("bootout", launchctl("bootout", target()))
	time.Sleep(3 * time.Second)
	ok, why := service(1)
	report("register", strconv.Itoa(ok)+" "+why)
	if works("bootout, register") {
		return
	}
	// The old way, a file of the user that names the program by its path.
	_, why = service(3)
	report("unregister", why)
	home, _ := os.UserHomeDir()
	plain := filepath.Join(home, "Library", "LaunchAgents", label+".plist")
	exe, _ := os.Executable()
	_ = os.MkdirAll(filepath.Dir(plain), 0o755)
	err := os.WriteFile(plain, []byte(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>Label</key><string>`+label+`</string>
<key>ProgramArguments</key><array><string>`+exe+`</string><string>agent</string></array>
<key>RunAtLoad</key><true/></dict></plist>`), 0o644)
	report("write "+plain, outcome(err))
	report("bootstrap", launchctl("bootstrap", fmt.Sprintf("gui/%d", os.Getuid()), plain))
	works("plain LaunchAgent")
	report("bootout", launchctl("bootout", target()))
	report("remove the file", outcome(os.Remove(plain)))
}

func finish(host, stage string) {
	app := bundle()
	pid, _ := strconv.Atoi(host)
	for i := 0; i < 100 && !errors.Is(unix.Kill(pid, 0), unix.ESRCH); i++ {
		time.Sleep(50 * time.Millisecond)
	}
	err := unix.RenamexNp(app, stage, unix.RENAME_SWAP)
	report("EXCHANGE", outcome(err))
	if err != nil {
		return
	}
	out, err := exec.Command("/usr/bin/open", "-n", app).CombinedOutput()
	report("open the new version", outcome(err)+" "+strings.TrimSpace(string(out)))
	time.Sleep(3 * time.Second)
	report("move the old bundle away", outcome(os.Rename(stage, filepath.Join(root, "old-"+version+".app"))))
}

// copyBundle writes a bundle that must not exist yet.
func copyBundle(from, to string) error {
	if _, err := os.Lstat(to); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s is in the way", to)
	}
	return filepath.WalkDir(from, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(from, p)
		dst := filepath.Join(to, rel)
		if d.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return os.WriteFile(dst, b, info.Mode().Perm())
	})
}
