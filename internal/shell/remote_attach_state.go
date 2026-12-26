// 本文件记录同一窗格从稳定等待到接入写入前的可观测变化。
package shell

import (
	"context"
	"syscall"
	"time"

	"whos-typing/internal/control"
)

const (
	attachQuietPeriod = 500 * time.Millisecond
	attachPollPeriod  = 25 * time.Millisecond
)

type attachActivity struct {
	input      uint64
	busy       uint64
	lastOutput time.Time
}

type attachState struct {
	attachActivity
	group int
}

func attachError(reason control.AttachReason, message, action string) error {
	return &control.AttachDiagnostic{Reason: reason, Message: message, SuggestedAction: action}
}

func attachHumanInput() error {
	return attachError(control.AttachHumanInput, "目标窗格有人工输入或尚未提交的内容", "请完成或取消当前输入，确认远端 Bash 空提示符后重新接入")
}

func attachNewOutput() error {
	return attachError(control.AttachTerminalOutput, "目标窗格出现了新输出", "请等待输出结束，确认远端 Bash 空提示符后重新接入")
}

func attachBusy(message string) error {
	return attachError(control.AttachForegroundBusy, message, "请等待当前操作结束。若已接管，请先交还 Agent，再确认远端 Bash 空提示符")
}

// attachState 检查接入资格。调用方须持有 s.mu。
func (s *Session) attachState(previous *attachState, recovery bool) (attachState, error) {
	if previous != nil && s.attachActivity.input != previous.input {
		return attachState{}, attachHumanInput()
	}
	if s.closed || s.send == nil || s.pty == nil || s.command == nil || s.command.Process == nil {
		return attachState{}, attachError(control.AttachUnknown, "目标终端尚未启动或已经结束", "请检查会话 ID 并选择仍然打开的 SSH 窗格")
	}
	if (previous != nil && s.attachActivity.busy != previous.busy) || s.paste != nil || s.transfer != nil ||
		(!recovery && (s.owner == ControlHumanTakeover || s.active != nil || s.queued != nil ||
			(previous == nil && s.remote != nil && s.remote.attaching))) {
		return attachState{}, attachBusy("目标窗格已由人类接管，或有命令、粘贴、文件传输正在处理")
	}
	if previous == nil && !recovery && s.remote != nil && s.remote.ready {
		return attachState{}, attachError(control.AttachForegroundBusy, "目标窗格已经接入远端 Bash", "使用 session status --json 查看当前接入状态")
	}
	group, err := s.foregroundGroup()
	if err != nil {
		return attachState{}, attachError(control.AttachUnknown, "无法读取目标窗格的前台进程组", "请确认 SSH 连接和远端 Bash 空提示符后重新接入")
	}
	if group <= 1 || group == s.command.Process.Pid || (previous != nil && group != previous.group) {
		return attachState{}, attachError(control.AttachForegroundBusy, "目标窗格的前台进程已切换或不在远端连接中", "请切回目标 SSH 窗格中的远端 Bash 空提示符后重新接入")
	}
	if s.keys > s.submitted || s.attachHumanWrites != 0 || (s.foregroundEdit && s.foregroundEditGroup == group) ||
		(recovery && s.dirty) || (s.remote != nil && !s.remote.attaching && s.remote.dirty) {
		return attachState{}, attachHumanInput()
	}
	if tty, ok := s.pasteTermios(); ok && tty.Lflag&syscall.ICANON != 0 && tty.Lflag&syscall.ECHO == 0 {
		return attachState{}, attachError(control.AttachForegroundBusy, "目标窗格正在等待密码或隐藏输入", "请完成当前交互，回到远端 Bash 空提示符后重新接入")
	}
	return attachState{attachActivity: s.attachActivity, group: group}, nil
}

// waitAttachStable 仅观察当前窗格，返回交给接入流程复查的快照。
func (s *Session) waitAttachStable(ctx context.Context, wait time.Duration) (attachState, error) {
	if err := ctx.Err(); err != nil {
		return attachState{}, err
	}
	s.mu.Lock()
	initial, err := s.attachState(nil, false)
	started := time.Now()
	s.mu.Unlock()
	if err != nil || wait == 0 {
		return initial, err
	}
	deadline := started.Add(wait)
	current := initial
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return attachState{}, ctx.Err()
		case <-timer.C:
		}
		s.mu.Lock()
		current, err = s.attachState(&initial, false)
		now := time.Now()
		s.mu.Unlock()
		if err != nil {
			return attachState{}, err
		}
		quietUntil := current.lastOutput
		if quietUntil.Before(started) {
			quietUntil = started
		}
		quietUntil = quietUntil.Add(attachQuietPeriod)
		if !quietUntil.After(deadline) && !now.Before(quietUntil) {
			return current, nil
		}
		if !now.Before(deadline) {
			if current.lastOutput != initial.lastOutput {
				return attachState{}, attachNewOutput()
			}
			return attachState{}, attachError(control.AttachUnknown, "在等待上限内未达到目标窗格的静默时长", "请确认目标窗格处于远端 Bash 空提示符，并使用更长的 --wait-stable 上限")
		}
		// 定期复查前台进程组，即使期间没有输入或输出。
		timer.Reset(min(attachPollPeriod, time.Until(quietUntil), time.Until(deadline)))
	}
}

// watchAttachConfirmation 复查没有伴随输入或输出的前台变化。
func (s *Session) watchAttachConfirmation(ctx context.Context, r *remoteSession, stop context.CancelCauseFunc) {
	ticker := time.NewTicker(attachPollPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.mu.Lock()
			if s.remote != r || !r.attaching || r.injected {
				s.mu.Unlock()
				return
			}
			err := s.checkAutoAttach(r)
			if err != nil {
				r.autoFailure = err
				stop(err)
			}
			s.mu.Unlock()
			if err != nil {
				return
			}
		}
	}
}

// noteAttachInput 记录按键、粘贴或终端送来的人工输入，调用方须持有 s.mu。
func (s *Session) noteAttachInput() {
	s.attachActivity.input++
	s.cancelAttachConfirmation(attachHumanInput)
}

// cancelAttachConfirmation 只结束尚未发送的自动接入确认，调用方须持有 s.mu。
func (s *Session) cancelAttachConfirmation(reason func() error) {
	if r := s.remote; r != nil && r.attaching && !r.injected && r.autoCancel != nil {
		r.autoCancel(reason())
	}
}
