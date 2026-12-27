// accts-agent is the part of the desktop client that runs without a window. It
// ships inside the application, which starts it. Nobody runs it by hand.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
)

func main() {
	if agent.AnswerSelfCheck(os.Args) {
		return
	}
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

// run returns the exit code. The application passes an action and its flags.
func run(args []string, in io.Reader, out, diag io.Writer) int {
	action := ""
	if len(args) > 0 {
		action, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet(action, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dir := fs.String("state-dir", "", "")
	mode := ""
	if action == "serve-local" {
		fs.StringVar(&mode, "mode", "background", "")
	}
	var checkup bool
	if action == "inspect-cloud" {
		fs.BoolVar(&checkup, "checkup", false, "")
	}
	known := action == "inspect-announcements" || action == "serve-local" || action == "inspect-local" || action == "inspect-cloud" || action == "observe-egress"
	if !known || fs.Parse(args) != nil || fs.NArg() != 0 || mode != "" && mode != "background" && mode != "session" {
		fmt.Fprintln(diag, "请使用桌面软件")
		return 2
	}
	if *dir == "" {
		base, err := os.UserConfigDir()
		if err != nil {
			fmt.Fprintln(diag, oauth.SanitizeError(err))
			return 1
		}
		*dir = filepath.Join(base, agent.DataFolder)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var err error
	switch action {
	case "serve-local":
		err = serveLocal(ctx, *dir, mode)
	case "inspect-local":
		err = encode(out, agent.InspectLocal(*dir, nil))
	case "inspect-announcements":
		var query agent.AnnouncementQuery
		if err = json.NewDecoder(io.LimitReader(in, 8192)).Decode(&query); err == nil {
			var reply any
			if reply, err = agent.InspectAnnouncements(ctx, *dir, query); err == nil {
				err = encode(out, reply)
			}
		}
	case "inspect-cloud":
		if checkup {
			var expected agent.UIConfig
			if json.NewDecoder(io.LimitReader(in, 16<<10)).Decode(&expected) != nil {
				return 2
			}
			err = encode(out, agent.InspectCheckup(ctx, *dir, expected))
			break
		}
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		err = encode(out, agent.InspectCloud(ctx, *dir, nil))
	case "observe-egress":
		go func() {
			// The desktop shell holds the other end. It closes when the shell
			// no longer wants this, and also when it crashes.
			_, _ = io.Copy(io.Discard, in)
			stop()
		}()
		agent.ObserveEgress(ctx, *dir)
	}
	if err != nil {
		fmt.Fprintln(diag, oauth.SanitizeError(err))
		return 1
	}
	return 0
}

func encode(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func serveLocal(parent context.Context, dir, mode string) error {
	defer agent.StartProcessLog(dir, "agent", agent.Build)()
	ctx, stop := context.WithCancel(parent)
	defer stop()
	srv, err := agent.NewLocalIPCServer(dir, "", nil)
	if err == nil {
		srv.HostMode = mode
		srv.SystemLaunch = mode == "background"
		if srv.SystemLaunch {
			watchIntervention(ctx, srv)
			watchUpdate(ctx, srv, dir)
		} else {
			go func() {
				if !srv.AwaitParent(ctx, 8*time.Second) && ctx.Err() == nil {
					log.Print("level=WARN 父进程握手超时，结束会话")
					stop()
				}
			}()
		}
		done := make(chan error, 1)
		go func() { done <- srv.Serve(ctx) }()
		select {
		case err = <-done:
			if ctx.Err() != nil {
				return nil
			}
		case <-ctx.Done():
			if err = srv.ShutdownLocal(context.Background()); err != nil {
				return err
			}
			select {
			case <-done:
			case <-time.After(agent.EndPatience):
				return context.DeadlineExceeded
			}
		}
	}
	if err != nil {
		log.Printf("level=ERROR 本机服务启动或退出失败 %s", oauth.SanitizeError(err))
		if mode == "background" && os.Getppid() == 1 {
			return nil
		}
	}
	return err
}
