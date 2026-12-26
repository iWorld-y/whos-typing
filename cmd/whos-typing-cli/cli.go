// 本文件执行 CLI 操作并输出结果。
package main

import (
	"encoding/json"
	"fmt"
	"io"

	"whos-typing/internal/control"
)

func printJSON(out io.Writer, value any) error { return json.NewEncoder(out).Encode(value) }

func runWithInput(args []string, stdin io.Reader, out, errOut io.Writer) int {
	if len(args) > 0 && args[0] == "ssh" {
		return runSSH(args[1:], out, errOut)
	}
	if handleLocalOption(args, out) {
		return 0
	}
	o, err := parseArgs(args)
	if err != nil {
		if o.action == "attach" {
			diagnostic := control.AttachDiagnostic{
				SessionID: o.session, Reason: control.AttachUnknown, Message: err.Error(),
				SuggestedAction: "运行 whos-typing-cli --help 核对接入参数",
			}
			if writeErr := printAttach(out, errOut, o.json, control.AttachResult{AttachDiagnostic: diagnostic}); writeErr != nil {
				fmt.Fprintln(errOut, writeErr)
			}
		} else {
			fmt.Fprintln(errOut, err)
		}
		return 2
	}
	code := 0
	switch o.action {
	case "exec", "command.status", "command.wait":
		if o.action == "exec" && !o.async {
			code, err = control.RunSession(o.session, o.command, o.expectHost, o.timeout, out)
			break
		}
		var info control.CommandInfo
		if o.async {
			info, err = control.SubmitCommand(o.session, o.command, o.expectHost)
		} else {
			info, err = control.QueryCommand(o.commandID, o.action == "command.wait", o.timeout)
		}
		if err == nil {
			code, err = printCommand(out, o, info)
		}
	case "session.read":
		err = control.ReadSessionFor(o.session, out)
	case "session.paste":
		err = control.PasteSession(o.session, stdin, out, errOut)
	case "session.status", "session.release":
		if o.action == "session.status" && o.json {
			err = control.StatusSessionJSON(o.session, out)
		} else {
			err = control.ControlSession(o.session, o.action, out)
		}
		if err == nil && o.action == "session.release" {
			_, err = fmt.Fprintln(out, "已交还终端控制权。")
		}
	case "attach":
		progress := out
		if o.json {
			progress = errOut
		}
		result := control.AttachSessionWithOptions(o.session, o.shell, control.AttachOptions{
			Auto: o.auto, WaitStable: o.waitStable,
		}, progress)
		err = printAttach(out, errOut, o.json, result)
		if !result.Success {
			code = 1
		}
	case "session.list":
		var list control.SessionList
		list, err = control.ListWorkspace()
		if err == nil {
			if o.json {
				err = printJSON(out, list)
			} else {
				for _, s := range list.Sessions {
					if _, err = fmt.Fprintf(out, "%s\t%s\t%s\t%s\t%s\n", s.SessionID, s.TabID, s.TabTitle, s.Title, s.Control); err != nil {
						break
					}
				}
			}
		}
	case "session.current":
		var current control.CurrentSession
		current, err = control.CurrentWorkspace()
		if err == nil {
			if o.json {
				err = printJSON(out, current)
			} else {
				_, err = fmt.Fprintf(out, "%s\t%s\t%s\t%s\t%s\twindow_focused=%t\n", current.SessionID, current.TabID, current.TabTitle, current.Title, current.Control, current.WindowFocused)
			}
		}
	case "tab.new", "session.split":
		var created control.CreatedSession
		if o.action == "tab.new" {
			created, err = control.CreateTab(o.focus)
		} else {
			created, err = control.SplitSession(o.session, o.direction, o.focus)
		}
		if err == nil {
			if o.json {
				err = printJSON(out, created)
			} else {
				_, err = fmt.Fprintf(out, "%s\t%s\n", created.SessionID, created.TabID)
			}
		}
	case "tab.rename":
		err = control.RenameTab(o.tab, o.title)
	case "session.focus":
		err = control.FocusSession(o.session)
	case "file.upload", "file.download", "file.copy":
		return runFileTransfer(o, out, errOut)
	}
	if err != nil {
		fmt.Fprintln(errOut, err)
		return 1
	}
	return code
}

// printCommand 将等待结果与查询本身的成功区分开，只有 wait 传递原退出码。
func printCommand(out io.Writer, o options, info control.CommandInfo) (int, error) {
	code := 0
	if o.action == "command.wait" {
		code = 1
		if info.ExitCode != nil {
			code = *info.ExitCode
		}
	}
	if o.json {
		return code, printJSON(out, info)
	}
	line := fmt.Sprintf("command_id=%s session_id=%s state=%s elapsed_ms=%d wait_timeout=%t", info.CommandID, info.SessionID, info.State, info.ElapsedMS, info.WaitTimeout)
	if info.ExitCode != nil {
		line += fmt.Sprintf(" exit_code=%d", *info.ExitCode)
	}
	if info.Message != "" {
		line += " " + info.Message
	}
	if info.SuggestedAction != "" {
		line += " " + info.SuggestedAction
	}
	_, err := fmt.Fprintln(out, line)
	return code, err
}

// printAttach 保持 JSON 输出只有一个最终结果，文本模式在失败时显示目标及建议。
func printAttach(out, errOut io.Writer, asJSON bool, result control.AttachResult) error {
	if asJSON {
		return printJSON(out, result)
	}
	if result.Success {
		_, err := fmt.Fprintln(out, result.Message)
		return err
	}
	id := result.SessionID
	if id == "" {
		id = "未确定"
	}
	_, err := fmt.Fprintf(errOut, "远端接入失败（会话 %s）。%s\n建议：%s\n", id, result.Message, result.SuggestedAction)
	return err
}
