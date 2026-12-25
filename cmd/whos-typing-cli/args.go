// 本文件解析会话和命令选项。
package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"whos-typing/internal/control"
	"whos-typing/internal/hostidentity"
)

type options struct {
	expectHost                                                        string
	action, session, command, commandID, direction, shell, tab, title string
	timeout                                                           time.Duration
	waitStable                                                        *time.Duration
	json, focus, auto, async, overwrite                               bool
	transfer                                                          control.TransferRequest
}

// parseArgs 只解析顶层选项，不拆分用户提供的命令字符串。
func parseArgs(args []string) (options, error) {
	var o options
	var timeoutSet, sessionSet, separator bool
	if len(args) > 1 && args[0] == "command" {
		if args[1] != "status" && args[1] != "wait" {
			return o, errors.New(usage)
		}
		o.action = "command." + args[1]
		args = args[2:]
	}
	for len(args) > 0 {
		switch args[0] {
		case "--expect-host":
			if o.action != "" || o.expectHost != "" || len(args) < 2 {
				return o, errors.New("--expect-host 仅可在执行命令时指定一次，且需要主机名或 IP")
			}
			if err := hostidentity.ValidateExpected(args[1]); err != nil {
				return o, err
			}
			o.expectHost, args = args[1], args[2:]
			continue
		case "--async":
			if o.async || o.action != "" {
				return o, errors.New("--async 仅可在执行命令时指定一次")
			}
			o.async, args = true, args[1:]
			continue
		case "--json":
			if o.json {
				return o, errors.New("--json 不能重复")
			}
			o.json, args = true, args[1:]
			continue
		case "--":
			separator = true
			args = args[1:]
		case "--session", "--timeout":
			if len(args) < 2 || args[1] == "" {
				return o, errors.New("顶层选项缺少参数")
			}
			if args[0] == "--session" {
				if sessionSet {
					return o, errors.New("--session 不能重复")
				}
				o.session, sessionSet = args[1], true
			} else {
				if timeoutSet {
					return o, errors.New("--timeout 不能重复")
				}
				var err error
				o.timeout, err = time.ParseDuration(args[1])
				if err != nil || o.timeout <= 0 {
					return o, errors.New("超时时间必须是大于 0 的时间值，例如 30s")
				}
				timeoutSet = true
			}
			args = args[2:]
			continue
		default:
			if o.action != "" && o.commandID == "" && args[0] != "" && !strings.HasPrefix(args[0], "--") {
				o.commandID, args = args[0], args[1:]
				continue
			}
		}
		break
	}
	if o.action != "" {
		if o.commandID == "" || sessionSet || separator || len(args) != 0 || (timeoutSet && o.action != "command.wait") {
			return o, errors.New(usage)
		}
		return o, nil
	}
	if !separator && len(args) > 0 && args[0] == "file" {
		if o.async {
			return o, errors.New("--async 不适用于文件传输")
		}
		if timeoutSet {
			return o, errors.New("--timeout 不适用于文件传输")
		}
		if err := parseFileArgs(&o, args[1:], sessionSet); err != nil {
			return o, err
		}
		return o, nil
	}
	if o.async && timeoutSet {
		return o, errors.New("--async 不等待执行结果，不能同时指定 --timeout")
	}
	if o.json && !o.async {
		return o, errors.New("执行时 --json 需要与 --async 一起使用")
	}
	if len(args) == 0 {
		return o, errors.New(usage)
	}
	if !separator && strings.HasPrefix(args[0], "--") {
		return o, fmt.Errorf("未知选项: %s", args[0])
	}
	if separator || len(args) == 1 || o.async {
		if len(args) != 1 {
			return o, errors.New("命令必须作为一个完整参数传入")
		}
		o.action, o.command = "exec", args[0]
		return o, nil
	}
	if o.expectHost != "" {
		return o, errors.New("--expect-host 仅适用于执行命令")
	}
	if args[0] == "attach" {
		o.action = "attach"
		o.json = slices.Contains(args[1:], "--json")
	}
	if timeoutSet {
		return o, errors.New("--timeout 仅适用于执行命令")
	}
	if len(args) >= 2 && args[0] == "session" {
		o.action = "session." + args[1]
		args = args[2:]
		switch o.action {
		case "session.paste":
			if !sessionSet {
				return o, errors.New("粘贴必须使用 --session 指定完整会话 ID")
			}
			if len(args) != 1 || args[0] != "--stdin" {
				return o, errors.New("用法: whos-typing-cli --session ID session paste --stdin")
			}
		case "session.read", "session.release", "session.focus":
			if len(args) != 0 {
				return o, errors.New(usage)
			}
		case "session.status":
			if len(args) == 1 && args[0] == "--json" {
				o.json = true
			} else if len(args) != 0 {
				return o, errors.New(usage)
			}
		case "session.list", "session.current":
			if sessionSet {
				return o, errors.New("会话查询不接受 --session")
			}
			if len(args) == 1 && args[0] == "--json" {
				o.json = true
			} else if len(args) != 0 {
				return o, errors.New(usage)
			}
		case "session.split":
			for len(args) > 0 {
				switch args[0] {
				case "--direction":
					if len(args) < 2 || o.direction != "" {
						return o, errors.New("请指定一次分屏方向")
					}
					o.direction, args = args[1], args[2:]
				case "--focus":
					if o.focus {
						return o, errors.New("--focus 不能重复")
					}
					o.focus, args = true, args[1:]
				case "--json":
					if o.json {
						return o, errors.New("--json 不能重复")
					}
					o.json, args = true, args[1:]
				default:
					return o, errors.New(usage)
				}
			}
			if o.direction != "right" && o.direction != "down" {
				return o, errors.New("分屏方向必须是 right 或 down")
			}
		default:
			return o, errors.New(usage)
		}
		return o, nil
	}
	if len(args) >= 2 && args[0] == "tab" && args[1] == "rename" {
		if sessionSet {
			return o, errors.New("标签页重命名不接受 --session")
		}
		if len(args) != 5 || args[2] != "--tab" || args[3] == "" {
			return o, errors.New("用法: tab rename --tab ID '标题'")
		}
		if strings.TrimSpace(args[4]) == "" {
			return o, errors.New("标签页名称不能为空")
		}
		o.action, o.tab, o.title = "tab.rename", args[3], args[4]
		return o, nil
	}
	if len(args) >= 2 && args[0] == "tab" && args[1] == "new" {
		if sessionSet {
			return o, errors.New("新建标签页不接受 --session")
		}
		o.action = "tab.new"
		for _, arg := range args[2:] {
			switch arg {
			case "--focus":
				if o.focus {
					return o, errors.New("--focus 不能重复")
				}
				o.focus = true
			case "--json":
				if o.json {
					return o, errors.New("--json 不能重复")
				}
				o.json = true
			default:
				return o, errors.New(usage)
			}
		}
		return o, nil
	}
	if o.action == "attach" {
		var remote, jsonSet bool
		args = args[1:]
		for len(args) > 0 {
			switch args[0] {
			case "--remote":
				if remote {
					return o, errors.New("--remote 不能重复")
				}
				remote, args = true, args[1:]
			case "--auto":
				if o.auto {
					return o, errors.New("--auto 不能重复")
				}
				o.auto, args = true, args[1:]
			case "--json":
				if jsonSet {
					return o, errors.New("--json 不能重复")
				}
				jsonSet, args = true, args[1:]
			case "--wait-stable":
				if len(args) < 2 || o.waitStable != nil {
					return o, errors.New("请指定一次稳定等待上限，例如 --wait-stable 3s")
				}
				wait, err := time.ParseDuration(args[1])
				if err != nil || wait < 0 {
					return o, errors.New("稳定等待上限必须为非负时间，例如 3s 或 0")
				}
				o.waitStable, args = &wait, args[2:]
			case "--shell":
				if len(args) < 2 || o.shell != "" {
					return o, errors.New("请指定一次远端 Shell")
				}
				o.shell, args = args[1], args[2:]
			default:
				return o, errors.New(usage)
			}
		}
		if !remote || o.shell != "bash" {
			return o, errors.New("远端接入仅支持 --remote --shell bash")
		}
		if o.waitStable != nil && !o.auto {
			return o, errors.New("--wait-stable 仅适用于 --auto")
		}
		return o, nil
	}
	return o, errors.New(usage)
}
