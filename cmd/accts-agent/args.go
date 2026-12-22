package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

type options struct {
	action, server, ca, dir, identity, name, code, socket, mode string
	insecure, help, json                                        bool
	protocol, schema                                            int
	homes                                                       []string
}
type command struct{ name, flags, description string }

const localFlags = " state-dir identity codex-home codex-home-path"
const remoteFlags = localFlags + " server ca insecure-local"

var commands = []command{
	{"enroll", remoteFlags + " name code json", "登记新设备，推荐从标准输入读取注册码"},
	{"run", remoteFlags, "运行 V1 连接，不启动 V2 用量采集。退出后暂清，维护前请先停止进程"},
	{"status", remoteFlags, "只读状态，指定服务器时查询远端"},
	{"return", remoteFlags + " json", "记录归还意图并请求确认"},
	{"renew", remoteFlags + " json", "只更新设备证书"},
	{"restore", localFlags + " json", "恢复本机登录，保留待办"},
	{"serve-local", localFlags + " socket mode", "启动后台服务。已停止时 background 可直接退出，session 需父进程握手"},
	{"check-compat", "state-dir codex-home codex-home-path protocol schema", "检查替换兼容性"},
	{"inspect-local", localFlags, "读取本机快照"},
	{"inspect-cloud", localFlags, "通过已绑定目标读取云端快照"},
	{"check-update", "state-dir", "通过标准输入读取更新检查参数"},
	{"observe-egress", "state-dir identity", "供桌面端调用，观测出口地址，标准输入关闭时结束"},
	{"version", "", "显示构建版本"},
}

func usage(w io.Writer) error {
	var s strings.Builder
	s.WriteString("用法 accts-agent [选项] <动作> [选项]\n帮助 -h / --help / help <动作>\n")
	for _, c := range commands {
		fmt.Fprintf(&s, "  %-16s %s\n", c.name, c.description)
	}
	s.WriteString("选项 -state-dir DIR -identity PEM -server HTTPS_URL -ca PEM -insecure-local (仅回环)\n  -codex-home DIR,... 或重复 -codex-home-path DIR（支持逗号）\n  -name NAME -code CODE -socket PATH -mode background|session -protocol N -schema N -json\n代理优先级为 HTTPS_PROXY/HTTP_PROXY、ALL_PROXY、系统手动代理。回环直连，不解析 PAC。\n")
	_, err := io.WriteString(w, s.String())
	return err
}

var errUsage = errors.New("命令或选项无效，请检查动作、选项值和重复参数")

func scanArgs(args []string) (options, error) {
	var o options
	fs := flag.NewFlagSet("accts-agent", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var csv string
	for k, p := range map[string]*string{"server": &o.server, "ca": &o.ca, "identity": &o.identity, "state-dir": &o.dir, "name": &o.name, "code": &o.code, "socket": &o.socket, "codex-home": &csv} {
		fs.StringVar(p, k, "", "")
	}
	fs.StringVar(&o.mode, "mode", "background", "")
	fs.Func("codex-home-path", "", func(v string) error { o.homes = append(o.homes, v); return nil })
	fs.BoolVar(&o.insecure, "insecure-local", false, "")
	fs.BoolVar(&o.json, "json", false, "")
	fs.IntVar(&o.protocol, "protocol", 2, "")
	fs.IntVar(&o.schema, "schema", agent.SnapshotSchemaVersion, "")
	seen := map[string]bool{}
	var flags []string
	end := false
	for len(args) > 0 {
		arg := args[0]
		args = args[1:]
		if !end && arg == "--" {
			end = true
			continue
		}
		if !end && strings.HasPrefix(arg, "-") {
			if arg == "-h" || arg == "--help" {
				o.help = true
				continue
			}
			key, value, has := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-"), "=")
			f := fs.Lookup(key)
			if f == nil || seen[key] && key != "codex-home-path" {
				return o, errUsage
			}
			seen[key] = true
			if _, ok := f.Value.(interface{ IsBoolFlag() bool }); !ok && !has {
				if len(args) == 0 || strings.HasPrefix(args[0], "-") {
					return o, errUsage
				}
				value, args = args[0], args[1:]
				has = true
			}
			if has {
				if strings.TrimSpace(value) == "" {
					return o, errUsage
				}
				arg = "-" + key + "=" + value
			}
			flags = append(flags, arg)
			continue
		}
		if arg == "help" && o.action == "" && !o.help && !end {
			o.help = true
			continue
		}
		if o.action != "" || arg == "" {
			return o, errUsage
		}
		o.action = arg
	}
	if fs.Parse(flags) != nil || fs.NArg() != 0 {
		return o, errUsage
	}
	if o.action == "" && o.help && len(flags) == 0 {
		return o, nil
	}
	i := slices.IndexFunc(commands, func(c command) bool { return c.name == o.action })
	if i < 0 {
		return o, errUsage
	}
	for k := range seen {
		if !slices.Contains(strings.Fields(commands[i].flags), k) {
			return o, errUsage
		}
	}
	if csv != "" {
		if len(o.homes) > 0 {
			return o, errUsage
		}
		for _, v := range strings.Split(csv, ",") {
			if strings.TrimSpace(v) == "" {
				return o, errUsage
			}
			o.homes = append(o.homes, strings.TrimSpace(v))
		}
	}
	if o.mode != "background" && o.mode != "session" {
		return o, errUsage
	}
	if o.server != "" {
		if _, err := agent.ValidateServerURL(o.server, o.insecure); err != nil {
			return o, fmt.Errorf("-server 地址无效 %w", err)
		}
		o.server = strings.TrimRight(o.server, "/")
	} else if !o.help && (o.action == "run" || o.action == "renew" || o.action == "enroll" || o.action == "status" && (seen["ca"] || seen["insecure-local"])) {
		return o, errors.New("请指定 -server")
	}
	return o, nil
}

// parseArgs honors -json even when another argument is wrong, so that a script
// always receives an object to read.
func parseArgs(args []string) (options, error) {
	o, err := scanArgs(args)
	for _, arg := range args {
		if arg == "--" {
			break
		}
		if err != nil && (arg == "-json" || arg == "--json" || arg == "-json=true" || arg == "--json=true") {
			o.json = true
		}
	}
	return o, err
}
