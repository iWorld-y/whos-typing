// 本文件管理文件传输期间的会话预留、接入代次绑定、身份复核、专用命令执行与协议写入。
package shell

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"whos-typing/internal/hostidentity"
)

// ErrTransferTakenOver 表示传输期间人工接管了该终端。
var ErrTransferTakenOver = errors.New("终端已由人类接管，传输已停止")

// ErrTransferAborted 表示传输因会话关闭、断线或取消而终止。
var ErrTransferAborted = errors.New("文件传输已中止")

// ErrTransferNotInProtocol 表示对端工具尚未完成合法握手或已退出，禁止写入协议字节。
var ErrTransferNotInProtocol = errors.New("对端未处于已握手的 ZMODEM 协议阶段，拒绝写入")

// TransferBinding 捕获发起传输时的精确 Shell 实例、远端接入代次令牌与主机/用户身份。
type TransferBinding struct {
	Session     *Session
	RemoteToken string
	Hostname    string
	User        string
}

// PromptTransferRequest 表示用户在已接入的远端交互式 Bash 提示符主动提交 rz/sz 后触发的文件选择请求。
type PromptTransferRequest struct {
	Direction   string // "upload" 或 "download"
	RemoteToken string // 本次远端接入代次令牌
	RemoteCWD   string // 触发时的远端工作目录
	RemoteArg   string // sz 传入的单个路径参数（rz 或裸 sz 为空）
}

// SetPromptTransferHandler 为 GUI 启用远端 Bash 提示符 rz/sz 临时命令入口及就绪回调；回调在独立协程触发且不得假设持锁。
func (s *Session) SetPromptTransferHandler(fn func(PromptTransferRequest)) {
	s.mu.Lock()
	s.onPromptTransfer = fn
	s.mu.Unlock()
}

type transferSession struct {
	session            *Session
	remote             *remoteSession
	requestID          string
	fromCLI            bool
	ownerBefore        ControlOwner
	group              int
	initialIdentity    hostidentity.Identity
	takenOver          bool
	aborted            bool
	abortReason        string
	writing            bool
	resetWriteDeadline bool
	cancelSent         bool
	cancelCh           chan struct{}
	cancelOnce         sync.Once
	onAbort            func(reason string, takenOver bool)
	demux              *transferDemux
}

func (t *transferSession) signalAbort(reason string, takenOver bool) {
	t.aborted = true
	if takenOver {
		t.takenOver = true
	}
	if t.abortReason == "" {
		t.abortReason = reason
	}
	t.cancelOnce.Do(func() {
		close(t.cancelCh)
	})
	if fn := t.onAbort; fn != nil {
		go fn(reason, takenOver)
	}
}

// TransferReservation 表示对单个已接入远端 Bash 会话的文件传输独占预留。
type TransferReservation struct {
	session     *Session
	state       *transferSession
	releaseOnce sync.Once
}

// CaptureTransferBinding 在 GUI 弹出文件选择器前捕获当前已接入远端 Bash 的绑定代次与身份。
func (s *Session) CaptureTransferBinding() (TransferBinding, hostidentity.Identity, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.send == nil || s.pty == nil {
		return TransferBinding{}, hostidentity.Unknown(remoteIdentityChannel), errors.New("目标会话尚未启动或已关闭")
	}
	if s.owner == ControlHumanTakeover {
		return TransferBinding{}, hostidentity.Unknown(remoteIdentityChannel), errors.New("目标终端已由人类接管，请先交还 Agent")
	}
	if s.remote == nil || s.remote.attaching {
		return TransferBinding{}, hostidentity.Unknown(remoteIdentityChannel), errors.New("目标会话尚未处于已接入的远端 Bash")
	}
	if !s.remote.ready || len(s.remote.idleOutput) != 0 || s.remote.dirty || s.remote.pending != 0 || s.remote.orphan != nil {
		return TransferBinding{}, hostidentity.Unknown(remoteIdentityChannel), errors.New("目标远端 Bash 尚未就绪")
	}
	if s.transfer != nil || s.direct != nil || s.queued != nil || s.active != nil || s.paste != nil {
		return TransferBinding{}, hostidentity.Unknown(remoteIdentityChannel), errors.New("目标会话正忙")
	}
	if s.drainingDemux != nil && s.drainingDemux.isActivelyDraining() {
		return TransferBinding{}, hostidentity.Unknown(remoteIdentityChannel), errors.New("上一次传输的对端工具尚未完全退出，请稍候或恢复远端接入")
	}
	id := s.sessionIdentityLocked()
	return TransferBinding{
		Session:     s,
		RemoteToken: s.remote.token,
		Hostname:    id.Hostname,
		User:        id.User,
	}, id, nil
}

// ReserveTransfer 尝试取得当前会话的独占传输权。只在短临界区检查并修改状态。
func (s *Session) ReserveTransfer(requestID string, fromCLI bool) (*TransferReservation, error) {
	return s.ReserveTransferBound(requestID, fromCLI, nil)
}

// ReserveTransferBound 在预留临界区内同时核验期望的 Shell、远端接入代次令牌及主机/用户，防止确认窗口内重连换机。
func (s *Session) ReserveTransferBound(requestID string, fromCLI bool, expected *TransferBinding) (*TransferReservation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if expected != nil && expected.Session != nil && expected.Session != s {
		return nil, errors.New("目标会话实例已变化，拒绝启动传输")
	}
	if s.closed || s.send == nil || s.pty == nil {
		return nil, errors.New("目标会话尚未启动或已关闭")
	}
	if s.owner == ControlHumanTakeover {
		return nil, errors.New("目标终端已由人类接管，请先交还 Agent")
	}
	if s.remote == nil {
		return nil, errors.New("目标会话尚未接入远端 Bash，无法进行 ZMODEM 文件传输")
	}
	if s.remote.attaching {
		return nil, errors.New("目标会话正在进行远端接入")
	}
	if expected != nil {
		if expected.RemoteToken == "" || s.remote.token != expected.RemoteToken {
			return nil, errors.New("远端接入绑定已更换（可能发生重连或重新接入），请重新发起传输")
		}
		curID := s.sessionIdentityLocked()
		if expected.Hostname != "" && curID.Hostname != "" && !strings.EqualFold(expected.Hostname, curID.Hostname) {
			return nil, fmt.Errorf("远端主机已变化（%s -> %s），拒绝启动传输", expected.Hostname, curID.Hostname)
		}
		if expected.User != "" && curID.User != "" && expected.User != curID.User {
			return nil, fmt.Errorf("远端用户已变化（%s -> %s），拒绝启动传输", expected.User, curID.User)
		}
	}
	if s.transfer != nil || s.direct != nil {
		return nil, errors.New("目标会话已有正在进行的文件传输")
	}
	if s.drainingDemux != nil && s.drainingDemux.isActivelyDraining() {
		return nil, errors.New("上一次传输的对端工具尚未完全退出，请等待提示符恢复或使用恢复远端接入")
	}
	if s.queued != nil || s.active != nil || s.paste != nil {
		return nil, errors.New("目标会话正忙（有命令或粘贴正在执行）")
	}
	if len(s.unconfirmed) != 0 || s.remote.orphan != nil {
		return nil, errors.New("目标远端存在结果未知的旧请求，请先接管并使用恢复远端接入")
	}
	if s.keys > s.submitted || s.attachHumanWrites != 0 || s.remote.dirty || s.remote.pasting || len(s.remote.pasteMark) != 0 {
		return nil, errors.New("目标会话有未提交的人工输入")
	}
	if !s.remote.ready || len(s.remote.idleOutput) != 0 || s.remote.pending != 0 {
		return nil, errors.New("目标远端 Bash 尚未就绪，请等待空提示符或恢复远端接入")
	}
	group, err := s.foregroundGroup()
	if err != nil || group <= 1 || (s.command != nil && s.command.Process != nil && group == s.command.Process.Pid) || group != s.remote.group {
		return nil, errors.New("目标会话前台已离开原远端连接")
	}
	if tty, ok := s.pasteTermios(); ok && tty.Lflag&syscall.ICANON != 0 && tty.Lflag&syscall.ECHO == 0 {
		return nil, errors.New("目标终端正在等待密码或隐藏输入")
	}
	initial := s.sessionIdentityLocked()
	if expected != nil {
		if initial.Hostname == "" && expected.Hostname != "" {
			initial.Hostname = expected.Hostname
		}
		if initial.User == "" && expected.User != "" {
			initial.User = expected.User
		}
	}
	t := &transferSession{
		session:         s,
		remote:          s.remote,
		requestID:       requestID,
		fromCLI:         fromCLI,
		ownerBefore:     s.owner,
		group:           group,
		initialIdentity: initial,
		cancelCh:        make(chan struct{}),
	}
	s.clearDirectArmedLocked()
	s.transfer = t
	s.attachActivity.busy++
	s.stopIdle()
	s.cancelAttachConfirmation(func() error { return attachBusy("目标窗格正在进行文件传输") })
	if fromCLI {
		s.setControl(ControlAgent)
	}
	return &TransferReservation{session: s, state: t}, nil
}

// OnAbort 注册在人工接管、会话关闭或远端断线时的回调。
func (r *TransferReservation) OnAbort(fn func(reason string, takenOver bool)) {
	s := r.session
	s.mu.Lock()
	r.state.onAbort = fn
	aborted := r.state.aborted
	takenOver := r.state.takenOver
	reason := r.state.abortReason
	s.mu.Unlock()
	if aborted && fn != nil {
		go fn(reason, takenOver)
	}
}

// CancelCh 在传输被接管、关闭或远端断线时关闭。
func (r *TransferReservation) CancelCh() <-chan struct{} { return r.state.cancelCh }

// TakenOver 报告该会话是否在本次传输期间被人类接管。
func (r *TransferReservation) TakenOver() bool {
	r.session.mu.Lock()
	defer r.session.mu.Unlock()
	return r.state.takenOver
}

// InitialIdentity 返回预留时记录的远端身份快照。
func (r *TransferReservation) InitialIdentity() hostidentity.Identity {
	return r.state.initialIdentity
}

// CheckBound 复核会话、远端接入代次、前台进程组和控制权仍归本次预留所有。
func (r *TransferReservation) CheckBound() error {
	s := r.session
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.checkTransferBoundLocked(r.state)
}

func (s *Session) checkTransferBoundLocked(t *transferSession) error {
	if t.takenOver || s.owner == ControlHumanTakeover {
		return ErrTransferTakenOver
	}
	if s.closed {
		return errors.New("目标会话已关闭")
	}
	if t.aborted {
		if t.abortReason != "" {
			return fmt.Errorf("%w: %s", ErrTransferAborted, t.abortReason)
		}
		return ErrTransferAborted
	}
	if s.transfer != t {
		return errors.New("传输预留已失效")
	}
	if s.remote != t.remote || s.remote == nil || s.remote.attaching {
		return errors.New("远端接入绑定已变化或失效")
	}
	if t.fromCLI && s.owner != ControlAgent {
		return errors.New("Agent 控制权已丧失")
	}
	group, err := s.foregroundGroup()
	if err != nil || group <= 1 || (s.command != nil && s.command.Process != nil && group == s.command.Process.Pid) {
		s.remote.ready = false
		s.remote.clearIdentity()
		return errors.New("目标会话前台已退回外层本地 Shell")
	}
	inTransferCmd := s.active != nil && s.active.transfer == t
	if !inTransferCmd && group != t.group {
		s.remote.ready = false
		s.remote.clearIdentity()
		return errors.New("目标会话前台进程组已变化")
	}
	return nil
}

// checkTransferProtocolWriteLocked 除绑定复核外，还确认本次工具已完成合法握手且尚未退出。
func (s *Session) checkTransferProtocolWriteLocked(t *transferSession) error {
	if err := s.checkTransferBoundLocked(t); err != nil {
		return err
	}
	if t.demux == nil || !t.demux.inProtocol() {
		return ErrTransferNotInProtocol
	}
	return nil
}

// IsRemoteReady 报告原绑定的远端 Bash 当前是否已确认回到空提示符。
func (r *TransferReservation) IsRemoteReady() bool {
	s := r.session
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.closed && s.remote == r.state.remote && s.remote != nil && !s.remote.attaching && s.remote.ready && s.active == nil && s.queued == nil
}

// MarkRemoteNotReady 在取消、超时或异常退出后显式标记远端未确认就绪，禁止后续自动写入。
func (r *TransferReservation) MarkRemoteNotReady() {
	s := r.session
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.remote == r.state.remote && s.remote != nil {
		s.remote.ready = false
		s.remote.clearIdentity()
	}
}

// Release 释放传输预留；若对端尚未见到 WT-ZM-END，将分流器解耦到被动吸收器，防止迟到协议帧泄漏。
func (r *TransferReservation) Release(completed bool) {
	if r == nil {
		return
	}
	r.releaseOnce.Do(func() {
		s := r.session
		s.mu.Lock()
		defer s.mu.Unlock()
		t := r.state
		if t.demux != nil {
			s.detachDemuxToDrainingLocked(t.demux, "传输已结束")
			t.demux = nil
		}
		if s.transfer != t {
			return
		}
		s.transfer = nil
		if !completed {
			if t.fromCLI && t.ownerBefore == ControlHuman && s.owner == ControlAgent {
				s.setControl(ControlHuman)
			} else if s.owner == ControlAgent {
				s.startIdle()
			}
		} else if s.owner == ControlAgent {
			s.startIdle()
		}
		s.reportBlockedInput()
	})
}

// VerifyIdentity 在预留的远端 Bash 内执行实时主机身份探测，并与初始绑定及期望主机核对。
func (r *TransferReservation) VerifyIdentity(ctx context.Context, expect string, requireExpectIfUnknown bool) (hostidentity.Identity, error) {
	if expect != "" {
		if err := hostidentity.ValidateExpected(expect); err != nil {
			return hostidentity.Unknown(remoteIdentityChannel), err
		}
	}
	if err := ctx.Err(); err != nil {
		return hostidentity.Unknown(remoteIdentityChannel), err
	}
	if err := r.CheckBound(); err != nil {
		return hostidentity.Unknown(remoteIdentityChannel), err
	}
	s := r.session
	t := r.state
	probe := &remoteIdentityProbe{nonce: rand.Text(), identity: hostidentity.Unknown(remoteIdentityChannel)}
	refresh := "__wt_ident_" + t.remote.token
	ips := `"${__wt_ips_` + t.remote.token + `-}"`
	report := "__wt_report_" + t.remote.token
	line := fmt.Sprintf("if builtin declare -F %s >/dev/null; then %s; %s(){ %s }; %s; unset -f %s; fi; __wt_restore_%s",
		refresh, refresh, report, bashTitlePrompt("\\036WT:"+t.remote.token+":M:V:"+probe.nonce, ips), report, report, t.remote.token)

	probeCtx, cancel := context.WithTimeout(ctx, identityTimeout)
	defer cancel()
	_, _, _, err := r.runCommandInternal(probeCtx, line, true, probe)
	if err != nil {
		return hostidentity.Unknown(remoteIdentityChannel), fmt.Errorf("实时核验远端主机身份失败: %w", err)
	}
	if err := r.CheckBound(); err != nil {
		return hostidentity.Unknown(remoteIdentityChannel), err
	}
	live := probe.identity
	if live.Status == "unknown" {
		return live, errors.New("无法核验远端主机身份（未获取到主机名或接口 IP）")
	}
	live.Status = "verified"

	initial := t.initialIdentity
	if initial.Status != "unknown" || initial.Hostname != "" || initial.User != "" {
		if initial.Hostname != "" && live.Hostname != "" && !strings.EqualFold(initial.Hostname, live.Hostname) {
			return live, fmt.Errorf("远端主机身份已变化，初始为 %q，当前为 %q", initial.Hostname, live.Hostname)
		}
		if initial.User != "" && live.User != "" && initial.User != live.User {
			return live, fmt.Errorf("远端用户身份已变化，初始为 %q，当前为 %q", initial.User, live.User)
		}
	} else if requireExpectIfUnknown && expect == "" {
		return live, errors.New("首次观测身份不足，请通过期望主机参数明确指定目标主机")
	}

	if expect != "" {
		if err := live.Check(expect); err != nil {
			return live, err
		}
	}

	s.mu.Lock()
	if s.remote == t.remote && s.remote != nil {
		s.remote.identity = live
	}
	s.mu.Unlock()
	return live, nil
}

// RunRemoteCommand 在预留的远端 Bash 中串行执行单条辅助命令，并返回命令是否已实际写入 PTY。
func (r *TransferReservation) RunRemoteCommand(ctx context.Context, command string, silent bool) (stdout []byte, exitCode int, sent bool, err error) {
	return r.runCommandInternal(ctx, command, silent, nil)
}

func (r *TransferReservation) runCommandInternal(ctx context.Context, command string, silent bool, probe *remoteIdentityProbe) ([]byte, int, bool, error) {
	if strings.IndexByte(command, 0) >= 0 {
		return nil, 1, false, errors.New("远端命令不能包含 NUL 字节")
	}
	if err := ctx.Err(); err != nil {
		return nil, 1, false, err
	}
	s := r.session
	t := r.state
	s.mu.Lock()
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return nil, 1, false, err
	}
	if err := s.checkTransferBoundLocked(t); err != nil {
		s.mu.Unlock()
		return nil, 1, false, err
	}
	if s.queued != nil || s.active != nil {
		s.mu.Unlock()
		return nil, 1, false, errors.New("目标会话已有正在执行的命令")
	}
	if !t.remote.ready || len(t.remote.idleOutput) != 0 || t.remote.dirty || t.remote.pending != 0 || t.remote.orphan != nil {
		s.mu.Unlock()
		return nil, 1, false, errors.New("远端 Bash 尚未回到空提示符")
	}
	output, err := os.CreateTemp(s.dir, "transfer-cmd-")
	if err != nil {
		s.mu.Unlock()
		return nil, 1, false, fmt.Errorf("创建临时输出文件失败: %w", err)
	}
	mergedCtx, cancel := context.WithCancel(ctx)
	req := &request{
		verifiedRemote: true,
		identityProbe:  probe,
		transfer:       t,
		transferCtx:    mergedCtx,
		transferSilent: silent,
		command:        command,
		output:         output,
		done:           make(chan struct{}),
		remote:         true,
		remoteBinding:  t.remote,
		humanBefore:    false,
	}
	req.barrier = []byte("\x00WT-REQUEST:" + s.token + ":" + filepath.Base(output.Name()))
	s.queued = req
	s.send(req.barrier)
	s.mu.Unlock()

	defer cancel()
	go func() {
		select {
		case <-t.cancelCh:
			cancel()
		case <-mergedCtx.Done():
		}
	}()

	res := s.waitCommand(mergedCtx, req)
	var data []byte
	if res.Output != nil {
		data, _ = io.ReadAll(res.Output)
		_ = res.Output.Close()
		_ = os.Remove(res.Output.Name())
	}
	s.mu.Lock()
	// 一旦已通过写锁内最终复核进入 PTY Write（writeStarted/injecting），即便 waitCommand 抢先返回，
	// 也必须视作命令可能已到达远端（wasSent=true），绝不能错误报告 not_published。
	wasSent := req.sent || req.writeStarted || req.injecting
	takenOver := t.takenOver
	s.mu.Unlock()
	if res.Err != nil {
		if takenOver {
			return data, res.ExitCode, wasSent, ErrTransferTakenOver
		}
		return data, res.ExitCode, wasSent, res.Err
	}
	return data, res.ExitCode, wasSent, nil
}

// WriteTransfer 先排队获取 s.writeMu，再复核绑定与已握手协议阶段，最后写入 PTY。
func (r *TransferReservation) WriteTransfer(ctx context.Context, p []byte) error {
	if len(p) == 0 {
		return nil
	}
	s := r.session
	t := r.state
	stop := context.AfterFunc(ctx, func() {
		s.abortTransferWrite(t)
	})
	defer stop()

	remaining := p
	for len(remaining) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		s.writeMu.Lock()
		s.mu.Lock()
		if err := ctx.Err(); err != nil {
			s.mu.Unlock()
			s.writeMu.Unlock()
			return err
		}
		if err := s.checkTransferProtocolWriteLocked(t); err != nil {
			s.mu.Unlock()
			s.writeMu.Unlock()
			return err
		}
		t.writing = true
		s.mu.Unlock()

		n, err := s.pty.Write(remaining)

		s.mu.Lock()
		t.writing = false
		if t.resetWriteDeadline {
			_ = s.pty.SetWriteDeadline(time.Time{})
			t.resetWriteDeadline = false
		}
		boundErr := s.checkTransferBoundLocked(t)
		s.mu.Unlock()
		s.writeMu.Unlock()

		if n > 0 {
			remaining = remaining[n:]
		}
		if err != nil {
			if boundErr != nil {
				return boundErr
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("写入终端协议数据失败: %w", err)
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

// abortTransferWrite 在取消、接管或关闭时立即打断可能阻塞在 PTY 写入上的协议写操作。
func (s *Session) abortTransferWrite(t *transferSession) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t != nil && t.writing && s.pty != nil {
		t.resetWriteDeadline = true
		_ = s.pty.SetWriteDeadline(time.Now())
	}
}

// WriteTransferCancel 每端至多发送一次取消序列，且仅当工具已握手、仍在协议中、未被接管时才写入。
func (r *TransferReservation) WriteTransferCancel(ctx context.Context) error {
	s := r.session
	t := r.state
	s.mu.Lock()
	if t.takenOver || s.owner == ControlHumanTakeover {
		s.mu.Unlock()
		return ErrTransferTakenOver
	}
	if t.cancelSent {
		s.mu.Unlock()
		return nil
	}
	if err := s.checkTransferProtocolWriteLocked(t); err != nil {
		s.mu.Unlock()
		return err
	}
	t.cancelSent = true
	s.mu.Unlock()

	seq := []byte{
		0x18, 0x18, 0x18, 0x18, 0x18, 0x18, 0x18, 0x18,
		0x08, 0x08, 0x08, 0x08, 0x08, 0x08, 0x08, 0x08, 0x08, 0x08,
	}
	cancelCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return r.WriteTransfer(cancelCtx, seq)
}

// abortTransferLocked 由持有 s.mu 的调用方调用；将尚未收尾的分流器转入被动吸收，不阻断人工接管。
func (s *Session) abortTransferLocked(reason string, takenOver bool) {
	t := s.transfer
	if t == nil {
		return
	}
	if t.writing && s.pty != nil {
		t.resetWriteDeadline = true
		_ = s.pty.SetWriteDeadline(time.Now())
	}
	if t.demux != nil {
		s.detachDemuxToDrainingLocked(t.demux, reason)
		t.demux = nil
	}
	t.signalAbort(reason, takenOver)
}
