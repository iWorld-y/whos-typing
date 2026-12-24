// 本文件定义远端接入诊断和会话绑定后的请求处理。
package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"time"
)

// AttachReason 表示窗口能从目标终端观测到的接入失败原因。
type AttachReason string

const (
	AttachHumanInput     AttachReason = "human_input"
	AttachTerminalOutput AttachReason = "terminal_output"
	AttachForegroundBusy AttachReason = "foreground_busy"
	AttachUnknown        AttachReason = "unknown"
)

// AttachDiagnostic 包含失败原因、对应会话和下一步操作。
type AttachDiagnostic struct {
	Reason          AttachReason `json:"reason,omitempty"`
	SessionID       string       `json:"session_id"`
	Message         string       `json:"message"`
	SuggestedAction string       `json:"suggested_action,omitempty"`
}

func (d *AttachDiagnostic) Error() string { return d.Message }

// AttachFailure 将错误转为诊断。会话 ID 由负责绑定目标的一方填写。
func AttachFailure(id string, err error) AttachDiagnostic {
	var diagnostic *AttachDiagnostic
	if errors.As(err, &diagnostic) {
		result := *diagnostic
		if id != "" {
			result.SessionID = id
		}
		return result
	}
	return AttachDiagnostic{
		SessionID: id, Reason: AttachUnknown, Message: err.Error(),
		SuggestedAction: "查看目标窗格和接入状态，确认远端 Bash 空提示符后再决定是否接入",
	}
}

// AttachResult 是 CLI 输出的单次接入结果。
type AttachResult struct {
	Success bool `json:"success"`
	AttachDiagnostic
}

// AttachWithStableWaiter 为已绑定的目标提供稳定等待。
type AttachWithStableWaiter interface {
	AttachAutoWithStableWait(context.Context, string, time.Duration, func() error) error
}

type attachDiagnosticsWorkspace interface {
	SupportsAttachDiagnostics() bool
}

func isAttach(action string) bool { return action == "attach" || action == "attach.auto" }

func attachReply(phase, id string, err error) response {
	reply := response{Phase: phase, SessionID: id}
	if err != nil {
		diagnostic := AttachFailure(id, err)
		reply.Error, reply.AttachDiagnostic = diagnostic.Message, &diagnostic
	}
	return reply
}

func handleAttach(ctx context.Context, conn net.Conn, req request, executor Executor, id string) {
	encoder := json.NewEncoder(conn)
	var err error
	switch {
	case req.WaitStable < 0 || (req.WaitStable != 0 && req.Action != "attach.auto"):
		err = errors.New("稳定等待上限必须为非负时间，且仅适用于自动接入")
	case req.Action == "attach":
		if attacher, ok := executor.(Attacher); ok {
			err = attacher.Attach(ctx, req.Shell, func(script string) error {
				return encoder.Encode(response{Phase: "instructions", SessionID: id, Script: script})
			})
		} else {
			err = errors.New("终端不支持远端接入")
		}
	default:
		notify := func() error { return encoder.Encode(attachReply("confirmation", id, nil)) }
		if attacher, ok := executor.(AttachWithStableWaiter); ok {
			err = attacher.AttachAutoWithStableWait(ctx, req.Shell, time.Duration(req.WaitStable), notify)
		} else if attacher, ok := executor.(AutoAttacher); ok && req.WaitStable == 0 {
			err = attacher.AttachAuto(ctx, req.Shell, notify)
		} else {
			err = errors.New("目标终端不支持所请求的自动接入方式")
		}
	}
	_ = encoder.Encode(attachReply("attached", id, err))
}

// DefaultAttachWait 是新版 CLI 自动接入的默认稳定等待上限。
const DefaultAttachWait = 3 * time.Second

// AttachOptions 包含 CLI 的接入方式以及可选的自动接入等待上限。
type AttachOptions struct {
	Auto       bool
	WaitStable *time.Duration
}

// AttachSessionWithOptions 请求接入，过程提示写入 progress，最终结果由调用方输出。
func AttachSessionWithOptions(id, shellName string, options AttachOptions, progress io.Writer) AttachResult {
	return requestAttach(socketPath(directory()), id, shellName, options, progress)
}

// AttachSession 将远端接入绑定到指定会话并输出人可读提示。
func AttachSession(id, shellName string, auto bool, out io.Writer) error {
	return attachSession(socketPath(directory()), id, shellName, auto, out)
}

func attachSession(path, id, shellName string, auto bool, out io.Writer) error {
	result := requestAttach(path, id, shellName, AttachOptions{Auto: auto}, out)
	if !result.Success {
		return &result.AttachDiagnostic
	}
	_, err := fmt.Fprintln(out, result.Message)
	return err
}

func requestAttach(path, id, shellName string, options AttachOptions, progress io.Writer) AttachResult {
	fail := func(err error) AttachResult { return AttachResult{AttachDiagnostic: AttachFailure(id, err)} }
	c, err := connectWorkspace(path)
	if err != nil {
		return fail(err)
	}
	defer c.conn.Close()
	req := request{Action: "attach", SessionID: id, Shell: shellName}
	if options.Auto {
		req.Action = "attach.auto"
		wait := DefaultAttachWait
		if options.WaitStable != nil {
			wait = *options.WaitStable
		}
		if c.attachDiagnostics {
			req.WaitStable = int64(wait)
		} else if wait > 0 {
			if options.WaitStable != nil {
				return fail(&AttachDiagnostic{
					Reason: AttachUnknown, Message: "旧窗口不支持指定稳定等待上限",
					SuggestedAction: "升级 Who's Typing 窗口后重新接入",
				})
			}
			if _, err := fmt.Fprintln(progress, "旧窗口不支持稳定等待，将按原流程接入。请先核对远端 Bash 空提示符。"); err != nil {
				return fail(err)
			}
		}
	}
	if err := c.send(req); err != nil {
		return fail(err)
	}
	for {
		r, err := c.reply()
		if err != nil {
			return fail(fmt.Errorf("终端连接已断开，接入结果未知: %w", err))
		}
		if r.SessionID != "" {
			id = r.SessionID
		}
		if r.Error != "" {
			if r.AttachDiagnostic != nil {
				return fail(r.AttachDiagnostic)
			}
			return fail(errors.New(r.Error))
		}
		switch r.Phase {
		case "instructions":
			if options.Auto {
				return fail(errors.New("终端响应格式错误"))
			}
			_, err = fmt.Fprintf(progress, "请在目标会话的远端 Bash 空提示符粘贴并执行以下一行：\n%s\n等待接入，按 Ctrl+C 可取消。\n", r.Script)
		case "confirmation":
			if !options.Auto {
				return fail(errors.New("终端响应格式错误"))
			}
			_, err = fmt.Fprintln(progress, "请在 Who's Typing 窗口确认目标会话的远端 Bash 空提示符。\n等待确认和接入，按 Ctrl+C 可取消。")
		case "attached":
			return AttachResult{Success: true, AttachDiagnostic: AttachDiagnostic{SessionID: id, Message: "远端 Bash 已接入。"}}
		default:
			return fail(errors.New("终端响应格式错误"))
		}
		if err != nil {
			return fail(err)
		}
	}
}
