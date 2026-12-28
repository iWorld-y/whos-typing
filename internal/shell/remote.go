// 本文件管理手动接入的远端 Bash 会话。
package shell

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"whos-typing/internal/control"
	"whos-typing/internal/hostidentity"
)

type remoteSession struct {
	token                 string
	marker                []byte
	bootstrap             string
	input                 []byte
	attachDone            chan error
	attaching             bool
	installed             bool
	ready                 bool
	pending               int
	promptWithPending     bool // 已收到配对提示符，但还有未匹配的回车，仅供人工确认恢复。
	dirty                 bool
	line                  []byte
	lineEdited            bool
	pasting               bool
	pasteMark             []byte
	exit                  bool
	orphan                *request
	prompt                string
	idleOutput            []byte
	group                 int
	activity              attachState
	auto                  []byte
	autoCtx               context.Context
	autoCancel            context.CancelCauseFunc
	autoFailure           error
	injected              bool
	injecting             bool
	resetWrite            bool
	echo                  []byte
	echoDone              bool
	recovery              bool
	previous              *remoteSession
	title                 *TitleContext
	identity              hostidentity.Identity
	pendingIdentity       *hostidentity.Identity
	pendingPromptTransfer *PromptTransferRequest
}

// Attach 等待用户在远端 Bash 中手动执行接入命令；它不会写入终端。
func (s *Session) Attach(ctx context.Context, shellName string, show func(string) error) error {
	return s.attach(ctx, shellName, show, false, nil)
}

func (s *Session) attach(ctx context.Context, shellName string, show func(string) error, recovery bool, stable *attachState) error {
	if shellName != "bash" {
		return errors.New("目前只支持接入远端 Bash")
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return fmt.Errorf("生成远端会话标识失败: %w", err)
	}
	r := &remoteSession{token: hex.EncodeToString(nonce[:]), attaching: true, attachDone: make(chan error, 1), recovery: recovery}
	r.marker = []byte("\x1eWT:" + r.token + ":")
	s.mu.Lock()
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return err
	}
	if s.closed || s.send == nil {
		s.mu.Unlock()
		return errors.New("终端会话尚未启动或已经结束")
	}
	if !recovery && s.remote != nil && (s.remote.orphan != nil || len(s.unconfirmed) != 0) {
		s.mu.Unlock()
		return errors.New("远端结果未知，请先接管并使用恢复远端接入")
	}
	if recovery {
		if err := s.canRecoverRemote(); err != nil {
			s.mu.Unlock()
			return err
		}
		s.clearDrainingDemuxLocked()
	}
	if s.paste != nil || s.transfer != nil || s.direct != nil || (!recovery && (s.active != nil || s.queued != nil)) || (s.remote != nil && (s.remote.attaching || (!recovery && s.remote.ready))) {
		s.mu.Unlock()
		return attachBusy("终端正在执行命令、处理粘贴、传输文件或已有远端接入")
	}
	if stable != nil || recovery {
		state, err := s.attachState(stable, recovery)
		if err == nil && stable != nil && state.lastOutput != stable.lastOutput {
			err = attachNewOutput()
		}
		if err != nil {
			s.mu.Unlock()
			return err
		}
		r.activity, r.group = state, state.group
	} else {
		group, err := s.foregroundGroup()
		if err != nil || group <= 1 || group == s.command.Process.Pid {
			s.mu.Unlock()
			return errors.New("无法确认外层 Shell 正在运行远端连接")
		}
		r.group = group
	}
	previous := s.remote
	r.previous = previous
	if previous != nil {
		previous.clearIdentity()
	}
	if s.remote != nil {
		s.retired = append(s.retired, s.remote)
	}
	tokens := make([]string, 0, len(s.retired))
	seen := make(map[string]bool, len(s.retired))
	for _, old := range s.retired {
		if !seen[old.token] {
			tokens = append(tokens, old.token)
			seen[old.token] = true
		}
	}
	r.bootstrap = remoteBootstrap(r.token, s.onPromptTransfer != nil, tokens...)
	s.attachActivity.busy++
	r.activity.busy = s.attachActivity.busy
	s.clearDirectArmedLocked()
	s.remote = r
	s.mu.Unlock()
	if recovery {
		defer func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.remote == nil && !s.closed {
				if group, err := s.foregroundGroup(); err == nil && group == previous.group {
					previous.ready = false
					s.remote = previous
				}
			}
		}()
	}
	if err := show(r.bootstrap); err != nil {
		s.cancelAttach(r)
		return err
	}
	timer := time.NewTimer(2 * time.Minute)
	defer timer.Stop()
	select {
	case err := <-r.attachDone:
		return err
	case <-ctx.Done():
		sent := s.cancelAttach(r)
		if sent {
			return errors.New("远端接入已取消，接入命令可能已执行，请确认远端状态")
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return errors.New("远端接入超时，请重新接入")
		}
		return errors.New("远端接入已取消")
	case <-timer.C:
		if s.cancelAttach(r) {
			return errors.New("远端接入超时，接入命令可能已执行，请确认远端状态")
		}
		return errors.New("远端接入超时，请重新接入")
	}
}

// AttachAuto 等待界面确认后，将接入命令排入终端输入队列。
func (s *Session) AttachAuto(ctx context.Context, shellName string, confirm func(context.Context) error) error {
	return s.AttachAutoWithStableWait(ctx, shellName, 0, confirm)
}

// AttachAutoWithStableWait 先确认目标窗格稳定，再发起一次自动接入。
func (s *Session) AttachAutoWithStableWait(ctx context.Context, shellName string, wait time.Duration, confirm func(context.Context) error) error {
	if shellName != "bash" {
		return errors.New("目前只支持接入远端 Bash")
	}
	if wait < 0 {
		return errors.New("稳定等待上限不能小于 0")
	}
	stable, err := s.waitAttachStable(ctx, wait)
	if err != nil {
		return err
	}
	return s.attachAuto(ctx, shellName, confirm, false, &stable)
}

func (s *Session) attachAuto(ctx context.Context, shellName string, confirm func(context.Context) error, recovery bool, stable *attachState) error {
	if confirm == nil {
		return errors.New("远端接入需要窗口确认")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	confirmation, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	err := s.attach(ctx, shellName, func(script string) error {
		s.mu.Lock()
		r := s.remote
		if r == nil || !r.attaching || r.bootstrap != script {
			s.mu.Unlock()
			return errors.New("远端接入已经结束")
		}
		if err := s.checkAutoAttach(r); err != nil {
			s.mu.Unlock()
			return err
		}
		r.autoCancel = stop
		s.mu.Unlock()
		go s.watchAttachConfirmation(confirmation, r, stop)
		err := confirm(confirmation)
		if cause := context.Cause(confirmation); cause != nil {
			return cause
		}
		if err != nil {
			return err
		}
		return s.queueAttach(ctx, script)
	}, recovery, stable)
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.New("远端接入超时，请重新确认")
	}
	if errors.Is(err, context.Canceled) {
		return errors.New("远端接入已取消")
	}
	return err
}

func (s *Session) queueAttach(ctx context.Context, script string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.remote
	if r == nil || !r.attaching || r.bootstrap != script || s.closed || s.send == nil {
		return errors.New("远端接入已经结束")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.checkAutoAttach(r); err != nil {
		return err
	}
	r.autoCtx = ctx
	r.auto = []byte("\x00WT-ATTACH:" + s.token + ":" + r.token)
	s.send(r.auto)
	return nil
}

// checkAutoAttach 由持有 s.mu 的调用方调用。
func (s *Session) checkAutoAttach(r *remoteSession) error {
	if r.autoFailure != nil {
		return r.autoFailure
	}
	if len(r.input) != 0 {
		return attachHumanInput()
	}
	current, err := s.attachState(&r.activity, r.recovery)
	if err != nil {
		return err
	}
	if current.lastOutput != r.activity.lastOutput {
		return attachNewOutput()
	}
	return nil
}

func (s *Session) foregroundGroup() (int, error) {
	raw, err := s.pty.SyscallConn()
	if err != nil {
		return 0, err
	}
	var group int32
	var errno syscall.Errno
	if err := raw.Control(func(fd uintptr) {
		_, _, errno = syscall.Syscall(syscall.SYS_IOCTL, fd, uintptr(syscall.TIOCGPGRP), uintptr(unsafe.Pointer(&group)))
	}); err != nil {
		return 0, err
	}
	if errno != 0 {
		return 0, errno
	}
	return int(group), nil
}

func (s *Session) cancelAttach(r *remoteSession) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.remote == r {
		r.clearIdentity()
		if r.injecting {
			r.resetWrite = true
			_ = s.pty.SetWriteDeadline(time.Now())
		}
		if r.injected {
			s.flushAttachEcho(r)
			s.state(false)
			s.reportBlockedInput()
		}
		s.retired = append(s.retired, r)
		s.remote = nil
	}
	return r.injected
}

func remoteQuote(text string) string {
	return "'" + strings.ReplaceAll(text, "'", "'\\''") + "'"
}

func remoteBootstrap(token string, enablePromptTransfer bool, oldTokens ...string) string {
	mark := "\\036WT:" + token + ":"
	prompt := "__wt_prompt_" + token
	emit := "__wt_emit_" + token
	generation := "__wt_generation_" + token
	begin := "__wt_begin_" + token
	restore := "__wt_restore_" + token
	end := "__wt_end_" + token
	previous := "__wt_previous_" + token
	data := "__wt_data_" + token
	ips := "__wt_ips_" + token
	refresh := "__wt_ident_" + token
	check := "__wt_check_" + token
	attr := "__wt_attr_" + token
	variable := "__wt_variable_" + token
	exitHook := "__wt_exit_" + token
	exitTrap := "__wt_exit_trap_" + token
	exitPID := "__wt_exit_pid_" + token
	exitCode := "__wt_exit_code_" + token
	exitStatus := "__wt_exit_status_" + token
	promptTransferSnippet := ""
	if enablePromptTransfer {
		ztr := "__wt_ztr_" + token
		promptTransferSnippet = strings.NewReplacer(
			"{{ZTR}}", ztr,
			"{{MARK}}", mark,
			"{{EXIT_PID}}", exitPID,
			"{{DATA}}", data,
		).Replace(strings.Join([]string{
			`{{ZTR}}(){ local m="$1"; shift;`,
			`if [[ $- != *i* || $$ != "${{{EXIT_PID}}}" || ${BASH_SUBSHELL:-0} != "${{{EXIT_PID}}_sub}" || ! -t 0 || ! -t 1 || -n "${{{DATA}}+x}" || ${#FUNCNAME[@]} -ne 2 ]]; then command "$m" "$@"; return $?; fi;`,
			`local arg="" cwd="${PWD-}" bc ba;`,
			`if [[ "$m" == "rz" ]]; then if (( $# > 0 )); then command rz "$@"; return $?; fi;`,
			`else if (( $# == 2 )) && [[ "$1" == "--" ]]; then arg="$2";`,
			`elif (( $# == 1 )); then if [[ "$1" == -* ]]; then command sz "$@"; return $?; fi; arg="$1";`,
			`elif (( $# > 1 )); then builtin printf 'whos-typing 仅支持单文件下载，请使用 sz 文件路径\n' >&2; return 2; fi; fi;`,
			`bc=$(builtin printf '%s' "$cwd" | command base64 2>/dev/null | command tr -d '\r\n' 2>/dev/null);`,
			`ba=$(builtin printf '%s' "$arg" | command base64 2>/dev/null | command tr -d '\r\n' 2>/dev/null);`,
			`if [[ -n "$arg" && -z "$ba" ]]; then builtin printf 'whos-typing 无法编码文件路径（缺少 base64）\n' >&2; return 1; fi;`,
			`builtin printf '{{MARK}}Z:%s:%s:%s\037' "$m" "$bc" "$ba"; };`,
			`if ! builtin alias rz >/dev/null 2>&1 && ! builtin declare -F rz >/dev/null 2>&1; then eval 'rz(){ {{ZTR}} rz "$@"; }'; fi;`,
			`if ! builtin alias sz >/dev/null 2>&1 && ! builtin declare -F sz >/dev/null 2>&1; then eval 'sz(){ {{ZTR}} sz "$@"; }'; fi;`,
		}, " "))
	}
	script := strings.Join([]string{
		`if [ -z "${BASH_VERSION-}" ] || [[ $- != *i* ]] || ! shopt -q promptvars; then builtin printf '{{MARK}}F\037';`,
		`else {{CHECK}}=0; for {{VARIABLE}} in PS1 PROMPT_COMMAND; do`,
		`{{ATTR}}=$(declare -p "${{{VARIABLE}}}" 2>/dev/null || :); {{ATTR}}="${{{ATTR}}#declare -}"; {{ATTR}}="${{{ATTR}}%% *}";`,
		`case "${{{ATTR}}}" in *r*) {{CHECK}}=1 ;; esac; done;`,
		`if [ "${{{CHECK}}}" = 1 ]; then unset {{CHECK}} {{ATTR}} {{VARIABLE}}; builtin printf '{{MARK}}F\037';`,
		`else unset {{CHECK}} {{ATTR}} {{VARIABLE}}; {{CLEANUP}} {{GEN}}=0;`,
		`{{EXIT_TRAP}}=$(trap -p EXIT); {{EXIT_PID}}=$$; {{EXIT_PID}}_sub=$BASH_SUBSHELL;`,
		`{{EXIT_HOOK}}(){ eval "set -- ${{{EXIT_TRAP}}}"; builtin printf '%s' "${3-}"; };`,
		`{{EXIT_CODE}}=$({{EXIT_HOOK}}); unset -f {{EXIT_HOOK}};`,
		`trap '{{EXIT_STATUS}}=$?; if [[ $$ == "${{{EXIT_PID}}}" && $BASH_SUBSHELL == "${{{EXIT_PID}}_sub}" ]]; then builtin printf "{{MARK}}X:%s:%s\037" "$$" "${{{EXIT_STATUS}}}"; if [[ -n "${{{EXIT_TRAP}}}" ]]; then if {{RESTORE}} "${{{EXIT_STATUS}}}"; then eval "${{{EXIT_CODE}}}"; else eval "${{{EXIT_CODE}}}"; fi; fi; fi' EXIT;`,
		`{{REFRESH}}(){ {{IPS}}=$({ ` + hostidentity.IPsShell + `; } | command base64 2>/dev/null | command tr -d '\n' 2>/dev/null); }; {{REFRESH}};`,
		`{{EMIT}}(){ builtin printf '{{MARK}}P:%s\037' "${{{GEN}}}"; };`,
		`{{PROMPT}}(){ local s=$? a p; a=$(declare -p PS1 2>/dev/null || :); a="${a#declare -}"; a="${a%% *}";`,
		`case "$a" in *r*) builtin printf '{{MARK}}F\037'; return "$s" ;; esac;`,
		`p="${PS1-}"; p=${p//'\[$({{EMIT}})\]'/};`,
		`if ! shopt -q promptvars; then PS1="$p"; builtin printf '{{MARK}}F\037'; return "$s"; fi;`,
		`{{META}} {{GEN}}=$(( ${{{GEN}}:-0} + 1 )); builtin printf '{{MARK}}C:%s\037' "${{{GEN}}}";`,
		`PS1="${p}"'\[$({{EMIT}})\]'; return "$s"; };`,
		`{{BEGIN}}(){ {{PREVIOUS}}=$?; builtin printf '{{MARK}}S\037'; return "${{{PREVIOUS}}}"; };`,
		`{{RESTORE}}(){ return "${1-${{{PREVIOUS}}}}"; };`,
		`{{END}}(){ local s=$1; unset {{DATA}} {{PREVIOUS}}; builtin printf '{{MARK}}E:%s\037' "$s"; return "$s"; };`,
		`{{PROMPT_TRANSFER}}`,
		`{{ATTR}}=$(declare -p PROMPT_COMMAND 2>/dev/null || :); {{ATTR}}="${{{ATTR}}#declare -}"; {{ATTR}}="${{{ATTR}}%% *}";`,
		`case "${{{ATTR}}}" in *a*) if (( BASH_VERSINFO[0] > 5 || (BASH_VERSINFO[0] == 5 && BASH_VERSINFO[1] >= 1) )); then PROMPT_COMMAND+=({{PROMPT}});`,
		`else PROMPT_COMMAND[0]="${PROMPT_COMMAND[0]}"$'\n'{{PROMPT}}; fi ;;`,
		`*) PROMPT_COMMAND="${PROMPT_COMMAND}"$'\n'{{PROMPT}} ;; esac;`,
		`unset {{ATTR}}; builtin printf '{{MARK}}I\037'; fi; fi`,
	}, " ")
	script = strings.NewReplacer(
		"{{CLEANUP}}", remoteCleanup(oldTokens), "{{META}}", bashTitlePrompt(mark+"M", `"${`+ips+`-}"`),
		"{{REFRESH}}", refresh, "{{IPS}}", ips, "{{PROMPT_TRANSFER}}", promptTransferSnippet,
		"{{MARK}}", mark, "{{PROMPT}}", prompt, "{{EMIT}}", emit,
		"{{GEN}}", generation, "{{BEGIN}}", begin, "{{RESTORE}}", restore,
		"{{END}}", end, "{{PREVIOUS}}", previous, "{{DATA}}", data,
		"{{CHECK}}", check, "{{ATTR}}", attr, "{{VARIABLE}}", variable,
		"{{EXIT_HOOK}}", exitHook, "{{EXIT_TRAP}}", exitTrap, "{{EXIT_PID}}", exitPID, "{{EXIT_CODE}}", exitCode, "{{EXIT_STATUS}}", exitStatus,
	).Replace(script)
	return "eval " + remoteQuote(script)
}

func remoteCommand(token, command string) (string, error) {
	if strings.IndexByte(command, 0) >= 0 {
		return "", errors.New("远端命令不能包含 NUL 字节")
	}
	var encoded strings.Builder
	encoded.Grow(len(command))
	for _, b := range []byte(command) {
		// 缩短交互式 Bash 的输入行。单引号、%b 转义符、历史展开符和非打印字节仍用八进制。
		if b >= ' ' && b <= '~' && b != '\'' && b != '\\' && b != '!' {
			encoded.WriteByte(b)
		} else {
			fmt.Fprintf(&encoded, `\0%03o`, b)
		}
	}
	data := "__wt_data_" + token
	return fmt.Sprintf(`__wt_begin_%s; %s="$(builtin printf '%%b_' '%s')"; __wt_restore_%s; eval "${%s%%_}"; __wt_end_%s "$?"`+"\r", token, data, encoded.String(), token, data, token), nil
}

func (r *remoteSession) attachInputMatches() bool {
	p := bytes.ReplaceAll(r.input, []byte("\x1b[200~"), nil)
	p = bytes.ReplaceAll(p, []byte("\x1b[201~"), nil)
	return bytes.Equal(p, []byte(r.bootstrap+"\r")) || bytes.Equal(p, []byte(r.bootstrap+"\n")) || bytes.Equal(p, []byte(r.bootstrap+"\r\n"))
}

// attachInputError 区分粘贴内容不匹配和仍有未提交按键，不记录输入内容。
func (r *remoteSession) attachInputError(s *Session) error {
	if !r.attachInputMatches() {
		input := bytes.ReplaceAll(r.input, []byte("\x1b[200~"), nil)
		input = bytes.ReplaceAll(input, []byte("\x1b[201~"), nil)
		expected := []byte(r.bootstrap + "\r")
		pos := 0
		for pos < len(input) && pos < len(expected) && input[pos] == expected[pos] {
			pos++
		}
		message := fmt.Sprintf("接入期间有其他输入或接入命令不完整（输入 %d 字节，期望 %d 字节，首处差异位置 %d）", len(input), len(expected), pos+1)
		reason := control.AttachUnknown
		if len(input) != 0 {
			reason = control.AttachHumanInput
		}
		return attachError(reason, message, "请在远端 Bash 空提示符重新发起接入，并使用新生成的完整命令")
	}
	if s.keys > s.submitted {
		return attachError(control.AttachHumanInput, "接入期间有其他输入或按键尚未提交", "请在远端 Bash 空提示符重新接入")
	}
	return nil
}

func (r *remoteSession) trackInput(s *Session, p []byte) {
	r.promptWithPending = false
	if match := kittyKey.FindSubmatch(p); !r.pasting && len(r.pasteMark) == 0 && len(match) != 0 {
		code, _ := strconv.Atoi(string(match[1]))
		mods := 1
		if len(match[2]) != 0 {
			mods, _ = strconv.Atoi(string(match[2]))
		}
		if code == 13 {
			r.submit(s)
		} else if code == 100 && (mods-1)&4 != 0 {
			r.exit = !r.dirty && r.pending == 0
			r.clearIdentity()
			r.pending++
		} else {
			r.dirty = true
			if mods == 1 && code >= 32 && code <= 126 {
				r.line = append(r.line, byte(code))
			} else {
				r.lineEdited = true
			}
		}
		return
	}
	for _, b := range p {
		if b == '\x1b' || len(r.pasteMark) != 0 {
			r.dirty = true
			r.pasteMark = append(r.pasteMark, b)
			mark := "\x1b[200~"
			if r.pasting {
				mark = "\x1b[201~"
			}
			for len(r.pasteMark) != 0 {
				if string(r.pasteMark) == mark {
					r.pasting = !r.pasting
					r.lineEdited = true
					r.pasteMark = nil
					break
				}
				if strings.HasPrefix(mark, string(r.pasteMark)) {
					break
				}
				r.trackInputByte(s, r.pasteMark[0])
				r.pasteMark = r.pasteMark[1:]
			}
			continue
		}
		r.trackInputByte(s, b)
	}
}

// trackInputByte 只将粘贴之外的换行视为提交，粘贴内容保持未提交状态。
func (r *remoteSession) trackInputByte(s *Session, b byte) {
	if r.pasting {
		r.dirty = true
		return
	}
	switch b {
	case '\r', '\n':
		r.submit(s)
	case 3:
		r.pendingPromptTransfer = nil
		r.pending++
		r.dirty = s.keys > s.submitted
		r.lineEdited = true
	case 4:
		r.pendingPromptTransfer = nil
		r.clearIdentity()
		r.exit = !r.dirty && r.pending == 0
		r.pending++
	default:
		r.pendingPromptTransfer = nil
		r.dirty = true
		if b >= 32 && b <= 126 {
			r.line = append(r.line, b)
		} else {
			r.lineEdited = true
		}
	}
}

func (r *remoteSession) submit(s *Session) {
	fields := strings.Fields(string(r.line))
	r.exit = !r.lineEdited && len(fields) > 0 && len(fields) <= 2 && (fields[0] == "exit" || fields[0] == "logout")
	r.clearIdentity()
	r.pending++
	r.dirty = s.keys > s.submitted
	r.line = nil
	r.lineEdited = false
}

// observeOutput 在就绪后发现非提示符控制输出时，将远端状态置为未知。
func (r *remoteSession) observeOutput(p []byte) {
	allowed := [][]byte{[]byte("\x1b[?2004h"), []byte("\x1b[K")}
	for _, b := range p {
		r.idleOutput = append(r.idleOutput, b)
		matches := false
		for _, sequence := range allowed {
			if bytes.Equal(r.idleOutput, sequence) {
				r.idleOutput = nil
				matches = true
				break
			}
			matches = matches || bytes.HasPrefix(sequence, r.idleOutput)
		}
		if !matches {
			r.idleOutput = nil
			r.ready = false
			r.promptWithPending = false
			return
		}
	}
}

func (s *Session) controlRemote(remote *remoteSession, mark string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.remote != remote {
		return true
	}
	switch {
	case strings.HasPrefix(mark, "M:"):
		remote.observeIdentity(s.active, mark)
		return true
	case strings.HasPrefix(mark, "Z:"):
		// 仅接受已接入且处于用户交互提交后的本次 token 提示符传输标记，暂存待 P:<gen> 就绪后再触发。
		if remote.attaching || s.onPromptTransfer == nil || s.active != nil || s.transfer != nil || remote.pending == 0 || s.owner == ControlHumanTakeover {
			return true
		}
		if req, ok := parsePromptTransferMark(remote.token, mark); ok {
			remote.pendingPromptTransfer = &req
		}
		return true
	case strings.HasPrefix(mark, "X:"):
		parts := strings.Split(mark, ":")
		if len(parts) != 3 {
			return false
		}
		pid, err := strconv.Atoi(parts[1])
		status, statusErr := strconv.Atoi(parts[2])
		if err != nil || pid <= 0 || statusErr != nil || status < 0 || status > 255 {
			return false
		}
		remote.pendingPromptTransfer = nil
		remote.ready = false
		remote.promptWithPending = false
		remote.clearIdentity()
		if s.transfer != nil && s.transfer.remote == remote {
			s.abortTransferLocked("远端 Bash 已退出", false)
		}
		s.clearDrainingDemuxForRemoteLocked(remote)
		if r := remote.orphan; r != nil {
			r.tracking.Unknown("远端接入已失效，命令结果未知")
		}
		if r := s.active; r != nil && r.remoteBinding == remote {
			s.captureOutput(r, nil, true)
			s.active = nil
			s.state(false)
			if r.finished {
				s.finish(r, r.exitCode, r.err)
			} else {
				s.markUnknown(r)
				if r.injecting {
					remote.orphan = r
				}
				s.finish(r, 1, errors.New("远端接入已失效，命令结果未知，请接管后恢复远端接入"))
			}
			s.reportBlockedInput()
		}
		return true
	case mark == "I":
		if remote.attaching {
			s.flushAttachEcho(remote)
			if err := remote.attachInputError(s); err != nil {
				s.failAttach(remote, err)
				return true
			}
			remote.installed = true
		}
		return true
	case mark == "F":
		remote.pendingPromptTransfer = nil
		if remote.attaching {
			s.flushAttachEcho(remote)
			s.failAttach(remote, attachError(control.AttachUnknown, "目标不是可交互的 Bash，或 promptvars 已关闭，或 PS1、PROMPT_COMMAND 不可修改", "请回到支持 promptvars 且允许修改 PS1 和 PROMPT_COMMAND 的交互式 Bash"))
		} else {
			remote.prompt = ""
			remote.promptWithPending = false
			if r := remote.orphan; r != nil {
				r.tracking.Unknown("远端钩子已失效，命令结果未知")
			}
			if r := s.active; r != nil && r.remoteBinding == remote {
				r.tracking.Unknown("远端钩子已失效，命令结果未知")
			}
			remote.ready = false
			s.markTitleUnknown()
		}
		return true
	case strings.HasPrefix(mark, "C:"):
		generation := strings.TrimPrefix(mark, "C:")
		if n, err := strconv.ParseUint(generation, 10, 64); err == nil && n > 0 {
			remote.prompt = generation
		}
		return true
	case strings.HasPrefix(mark, "P:"):
		generation := strings.TrimPrefix(mark, "P:")
		if remote.prompt == "" || remote.prompt != generation {
			return true
		}
		remote.prompt = ""
		remote.idleOutput = nil
		remote.commitPromptIdentity()
		if remote.attaching {
			if !remote.installed {
				return true
			}
			if err := remote.attachInputError(s); err != nil {
				s.failAttach(remote, err)
				return true
			}
			remote.attaching = false
			if remote.title != nil {
				s.setTitleContext(*remote.title)
				remote.title = nil
			}
			remote.ready = true
			remote.input = nil
			if remote.injected {
				s.state(false)
				s.reportBlockedInput()
				s.startIdle()
			}
			remote.attachDone <- nil
			return true
		}
		if remote.title != nil {
			s.setTitleContext(*remote.title)
			remote.title = nil
		}
		if r := s.active; r != nil && r.remoteBinding == remote {
			s.active = nil
			s.state(false)
			if r.finished {
				remote.ready = remote.pending == 0 && !remote.dirty
				s.finish(r, r.exitCode, r.err)
			} else {
				s.captureOutput(r, nil, true)
				remote.ready = false
				s.finish(r, 1, errors.New("远端返回提示符，但未报告命令完成状态"))
			}
			s.reportBlockedInput()
		} else if remote.orphan != nil {
			r := remote.orphan
			if !r.finished {
				r.tracking.Unknown("远端返回提示符，但未报告命令完成状态")
			}
			remote.orphan = nil
			remote.ready = r.finished && remote.pending == 0 && !remote.dirty
		} else if remote.pending > 0 {
			remote.pending--
			remote.promptWithPending = remote.pending > 0
			remote.ready = remote.pending == 0 && !remote.dirty
			if remote.pending == 0 {
				remote.exit = false
			}
		}
		var promptReq *PromptTransferRequest
		var promptFn func(PromptTransferRequest)
		if remote.pendingPromptTransfer != nil {
			req := remote.pendingPromptTransfer
			remote.pendingPromptTransfer = nil
			if s.onPromptTransfer != nil && remote.ready && !remote.dirty && remote.pending == 0 && len(remote.idleOutput) == 0 &&
				s.active == nil && s.queued == nil && s.transfer == nil && s.paste == nil && s.owner != ControlHumanTakeover {
				if req.RemoteCWD == "" && remote.identity.CWD != "" {
					req.RemoteCWD = remote.identity.CWD
				}
				promptReq = req
				promptFn = s.onPromptTransfer
			}
		}
		if !remote.ready {
			remote.clearIdentity()
		}
		s.armIdle()
		if promptReq != nil && promptFn != nil {
			go promptFn(*promptReq)
		}
		return true
	case mark == "S":
		if r := s.active; r != nil && r.remoteBinding == remote {
			if r.identityProbe == nil && !r.transferSilent {
				command := strings.ReplaceAll(r.command, "\n", "\r\n")
				s.parsed = append(s.parsed, []byte("\r\n[CLI] "+command+"\r\n")...)
			}
			r.started = true
		} else if remote.orphan != nil {
			remote.orphan.started = true
		}
		return true
	case strings.HasPrefix(mark, "E:"):
		code, err := strconv.Atoi(strings.TrimPrefix(mark, "E:"))
		if err != nil || code < 0 || code > 255 {
			return false
		}
		if r := s.active; r != nil && r.remoteBinding == remote && r.started {
			s.captureOutput(r, nil, true)
			r.complete(code)
			s.confirmFinished(r)
			s.startIdle()
			time.AfterFunc(2*time.Second, func() { s.finishWithoutPrompt(r) })
		} else if remote.orphan != nil && remote.orphan.started {
			remote.orphan.complete(code)
			s.confirmFinished(remote.orphan)
			s.startIdle()
		}
		return true
	}
	return false
}

// failAttach 由持有 s.mu 的调用方调用。
func (s *Session) failAttach(remote *remoteSession, err error) {
	remote.clearIdentity()
	if !remote.injected && remote.autoCancel != nil {
		remote.autoCancel(err)
	}
	remote.attaching = false
	if remote.injected {
		s.flushAttachEcho(remote)
		s.state(false)
		s.reportBlockedInput()
	}
	s.retired = append(s.retired, remote)
	s.remote = nil
	remote.attachDone <- err
}

// remoteDisconnected 在本地 Shell 提示符出现时结束远端状态。
func (s *Session) remoteDisconnected() {
	remote := s.remote
	remote.pendingPromptTransfer = nil
	remote.clearIdentity()
	if s.transfer != nil && s.transfer.remote == remote {
		s.abortTransferLocked("远端连接已断开", false)
	}
	s.clearDrainingDemuxForRemoteLocked(remote)
	if remote.attaching {
		if !remote.injected && remote.autoCancel != nil {
			s.failAttach(remote, attachBusy("远端连接已结束，目标已返回外层 Shell"))
		} else {
			s.failAttach(remote, errors.New("远端连接已结束，接入未完成"))
		}
	} else {
		if r := remote.orphan; r != nil {
			r.tracking.Unknown("远端连接已结束，命令结果未知")
		}
		if r := s.queued; r != nil && r.remoteBinding == remote {
			s.queued = nil
			s.finish(r, 1, errors.New("远端连接已结束"))
		}
		if r := s.active; r != nil && r.remoteBinding == remote {
			if r.injecting {
				r.resetWriteDeadline = true
				_ = s.pty.SetWriteDeadline(time.Now())
			}
			s.captureOutput(r, nil, true)
			s.markUnknown(r)
			s.active = nil
			s.state(false)
			s.finish(r, 1, errors.New("远端连接已结束，命令结果未知"))
		}
		s.retired = append(s.retired, remote)
		s.remote = nil
	}
	s.pending = 0
	if !remote.dirty && (remote.pending == 0 || remote.exit) {
		s.dirty = false
		s.ready = true
	} else {
		s.dirty = true
		s.ready = false
	}
}

func parsePromptTransferMark(token, mark string) (PromptTransferRequest, bool) {
	parts := strings.Split(mark, ":")
	if len(parts) != 4 || parts[0] != "Z" {
		return PromptTransferRequest{}, false
	}
	var dir string
	switch parts[1] {
	case "rz":
		dir = control.TransferUpload
	case "sz":
		dir = control.TransferDownload
	default:
		return PromptTransferRequest{}, false
	}
	cwdBytes, err := base64.StdEncoding.DecodeString(parts[2])
	if err != nil {
		return PromptTransferRequest{}, false
	}
	argBytes, err := base64.StdEncoding.DecodeString(parts[3])
	if err != nil {
		return PromptTransferRequest{}, false
	}
	cwd, arg := string(cwdBytes), string(argBytes)
	for _, s := range []string{cwd, arg} {
		for i := 0; i < len(s); i++ {
			if s[i] == 0 || s[i] < 0x20 || s[i] == 0x7f {
				return PromptTransferRequest{}, false
			}
		}
	}
	return PromptTransferRequest{
		Direction:   dir,
		RemoteToken: token,
		RemoteCWD:   cwd,
		RemoteArg:   arg,
	}, true
}
