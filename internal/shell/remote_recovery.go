// 本文件提供人类确认后的远端重新接入，不开放 CLI 绕过接管保护。
package shell

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// ErrRemoteNotReady 表示远端状态需要由用户确认后重新接入。
var ErrRemoteNotReady = errors.New("远端状态未同步，请确认 Bash 空提示符后重新接入")

// RecoverRemote 仅供界面主动恢复；确认、输入校验及握手完成前保留人类控制权。
func (s *Session) RecoverRemote(ctx context.Context, confirm func(context.Context) error) error {
	if err := s.attachAuto(ctx, "bash", confirm, true, nil); err != nil {
		return err
	}
	return s.ReturnControl()
}

// canRecoverRemote 由持有 s.mu 的调用方调用，不把未知结果当作已完成。
func (s *Session) canRecoverRemote() error {
	if s.remote == nil || (s.owner != ControlHumanTakeover && !s.canRecoverPendingPrompt()) {
		return errors.New("只有人类接管的远端会话可以重新接入")
	}
	if s.remote.attaching || (s.transfer != nil && s.transfer.writing) || (s.active != nil && (!s.active.remote || s.active.injecting)) || (s.remote.orphan != nil && s.remote.orphan.injecting) {
		return errors.New("命令输入仍在发送，请稍后恢复远端接入")
	}
	if s.remote.dirty || s.remote.pasting || len(s.remote.pasteMark) != 0 || s.keys > s.submitted {
		return errors.New("请先完成或取消当前输入，再重新接入")
	}
	return nil
}

// canRecoverPendingPrompt 只允许人工确认提示符，不能据此推断前台已空闲或直接清零 pending。
func (s *Session) canRecoverPendingPrompt() bool {
	r := s.remote
	return s.owner == ControlHuman && r != nil && r.promptWithPending && !r.attaching &&
		!r.dirty && !r.pasting && len(r.pasteMark) == 0 && len(r.idleOutput) == 0 &&
		s.keys == s.submitted && !s.dirty && s.attachHumanWrites == 0 &&
		s.queued == nil && s.active == nil && s.paste == nil && s.transfer == nil && s.direct == nil &&
		r.orphan == nil && len(s.unconfirmed) == 0
}

// abandonRemoteRequests 在确认且发送边界稳定后放弃旧请求等待。
func (s *Session) abandonRemoteRequests(old *remoteSession) {
	if r := s.queued; r != nil && r.remoteBinding == old {
		s.queued = nil
		s.finish(r, 1, errors.New("恢复远端接入，排队命令未发送"))
	}
	if r := s.active; r != nil && r.remoteBinding == old {
		s.active = nil
		if r.finished {
			s.finish(r, r.exitCode, r.err)
		} else if r.started || len(r.inject) == 0 {
			s.captureOutput(r, nil, true)
			s.markUnknown(r)
			s.finish(r, 1, errors.New("已放弃等待，命令结果未知"))
		} else {
			s.finish(r, 1, errors.New("恢复远端接入，命令未发送"))
		}
		s.state(false)
	}
	for r := range s.unconfirmed {
		if r.remoteBinding == old {
			r.tracking.Unknown("已放弃等待，命令结果未知")
			s.unknownHistory = true
			delete(s.unconfirmed, r)
		}
	}
	old.orphan = nil
	old.clearIdentity()
}

// remoteCleanup 只移除本窗口先前安装的钩子，保留用户原有提示符命令。
func remoteCleanup(tokens []string) string {
	var script strings.Builder
	for _, token := range tokens {
		prompt, emit := "__wt_prompt_"+token, "__wt_emit_"+token
		exitHook, exitTrap := "__wt_exit_status_"+token, "__wt_exit_trap_"+token
		fmt.Fprintf(&script, `if [[ "$(trap -p EXIT)" == *%[1]s* ]]; then if [[ -n "${%[2]s}" ]]; then eval "${%[2]s}"; else trap - EXIT; fi; fi; unset %[2]s __wt_exit_pid_%[3]s __wt_exit_pid_%[3]s_sub __wt_exit_code_%[3]s __wt_exit_status_%[3]s; `, exitHook, exitTrap, token)
		index := "__wt_cleanup_" + token
		fmt.Fprintf(&script, `for %[1]s in "${!PROMPT_COMMAND[@]}"; do if [[ "${PROMPT_COMMAND[$%[1]s]}" == %[2]s ]]; then unset 'PROMPT_COMMAND[%[1]s]'; else PROMPT_COMMAND[$%[1]s]="${PROMPT_COMMAND[$%[1]s]//$'\n'%[2]s/}"; fi; done; unset %[1]s; `, index, prompt)
		fmt.Fprintf(&script, "unset -f __wt_ident_%s; unset __wt_ips_%s; ", token, token)
		fmt.Fprintf(&script, `for __wt_zc in rz sz; do if [[ "$(builtin declare -f "$__wt_zc" 2>/dev/null)" == *__wt_ztr_%[1]s* ]]; then unset -f "$__wt_zc"; fi; done; unset -f __wt_ztr_%[1]s; unset __wt_zc; `, token)
		fmt.Fprintf(&script, `PS1=${PS1//'\[$(%s)\]'/}; unset -f %s %s __wt_begin_%s __wt_restore_%s __wt_end_%s; unset __wt_generation_%s __wt_previous_%s __wt_data_%s; `, emit, prompt, emit, token, token, token, token, token, token)
	}
	return script.String()
}
