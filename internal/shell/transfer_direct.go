// 本文件实现未接入远端 Bash 时的免接入 ZMODEM 人工意图识别、有界握手分流、互斥占用与取消恢复。
package shell

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"whos-typing/internal/control"
)

const (
	directArmedDuration   = 8 * time.Second
	directSniffMaxBytes   = 64
	directSniffFlushDelay = 300 * time.Millisecond
	directDrainTimeout    = 400 * time.Millisecond
	directCancelTimeout   = 2 * time.Second
	directDefaultSelLimit = 60 * time.Second
)

// directCancelSeq 是标准 ZMODEM 协议取消序列（8x CAN + 10x BS，绝不附带回车）。
var directCancelSeq = []byte{
	0x18, 0x18, 0x18, 0x18, 0x18, 0x18, 0x18, 0x18,
	0x08, 0x08, 0x08, 0x08, 0x08, 0x08, 0x08, 0x08, 0x08, 0x08,
}

// DirectTransferOffer 描述在未接入 Bash 的窗格中识别到的单次有效 ZMODEM 握手。
type DirectTransferOffer struct {
	Token     string
	Direction string // "upload" (ZRINIT) 或 "download" (ZRQINIT)
}

// SetDirectTransferHandler 为 GUI 启用未接入 Bash 终端的免接入 ZMODEM 握手识别回调。
func (s *Session) SetDirectTransferHandler(fn func(DirectTransferOffer)) {
	s.mu.Lock()
	s.onDirectTransfer = fn
	s.mu.Unlock()
}

// SetDirectSelectionTimeout 仅用于测试覆盖选择等待超时上限。
func (s *Session) SetDirectSelectionTimeout(d time.Duration) {
	s.mu.Lock()
	s.directSelectionLimit = d
	s.mu.Unlock()
}

type directIntentState uint8

const (
	intentEmpty directIntentState = iota
	intentR
	intentRZ
	intentRZArgs
	intentS
	intentSZ
	intentSZArgs
	intentOther
)

// directIntentTracker 仅用有限状态机识别人工提交的 rz / sz 前缀及参数尾部的可确认编辑长度，
// 绝不缓存完整输入行、参数内容或口令。
type directIntentTracker struct {
	state         directIntentState
	argsLen       int  // 进入 intentRZArgs/intentSZArgs 后已确认的字符长度（含首个分隔符，不存内容）
	argsUncertain bool // 出现 Tab 等无法确认长度的输入后，遇到退格保守退回 intentOther
	pasting       bool
	pasteMark     []byte
}

func (t *directIntentTracker) reset(st directIntentState) {
	t.state = st
	t.argsLen = 0
	t.argsUncertain = false
}

type directArmedWindow struct {
	direction   string
	expectFrame uint8
	expiresAt   time.Time
}

type directState uint8

const (
	directAwaitSelection directState = iota
	directCancelling                 // 已原子认领取消，正在排队写取消序列；尚未进入 drainTimer
	directStreaming
	directDraining
	directDone
)

// directTransferSession 锁顺序约定：始终严格遵循 s.writeMu -> s.mu -> d.mu。
type directTransferSession struct {
	session     *Session
	token       string
	direction   string
	expectFrame uint8

	// writing 与 resetWriteDeadline 由 s.mu 保护，便于与 s.pty 写期限协调。
	writing            bool
	resetWriteDeadline bool

	// streamTail 仅由 Session.Read 单协程读写。
	streamTail []byte

	mu              sync.Mutex
	state           directState
	initial         []byte // 首次有效握手帧，供启动本机工具后原样交付
	initialConsumed bool
	buf             []byte // directStreaming 阶段的有界接收缓冲
	aborted         bool
	abortErr        error
	peerExited      bool
	cancelSent      bool
	dataReady       chan struct{}
	spaceReady      chan struct{}
	abortCh         chan struct{}
	abortOnce       sync.Once
	selTimer        *time.Timer
	drainTimer      *time.Timer
}

// DirectReservation 表示对未接入窗格正在进行的免接入 ZMODEM 传输的独占控制句柄。
type DirectReservation struct {
	session     *Session
	direct      *directTransferSession
	releaseOnce sync.Once
}

func (s *Session) reinjectDirectNormalLocked(data []byte) {
	if len(data) == 0 || s.closed {
		return
	}
	s.directReinject = append(s.directReinject, data...)
	s.wakeReadLocked()
}

func (s *Session) wakeReadLocked() {
	if s.closed || s.pty == nil {
		return
	}
	s.readWake = true
	_ = s.pty.SetReadDeadline(time.Now())
}

func (s *Session) trackDirectIntentLocked(p []byte) {
	if s.remote != nil || s.closed || s.onDirectTransfer == nil || s.active != nil || s.queued != nil || s.transfer != nil || s.direct != nil || s.paste != nil {
		s.directIntent.reset(intentEmpty)
		return
	}
	if tty, ok := s.pasteTermios(); ok && tty.Lflag&syscall.ICANON != 0 && tty.Lflag&syscall.ECHO == 0 {
		// 密码或隐藏输入状态绝不记录也不触发握手等待。
		s.directIntent.reset(intentOther)
		return
	}
	if match := kittyKey.FindSubmatch(p); !s.directIntent.pasting && len(s.directIntent.pasteMark) == 0 && len(match) != 0 {
		code, _ := strconv.Atoi(string(match[1]))
		mods := 1
		if len(match[2]) != 0 {
			mods, _ = strconv.Atoi(string(match[2]))
		}
		if code == 13 && mods == 1 {
			s.commitDirectIntentLocked()
		} else if mods == 1 && ((code >= 32 && code <= 126) || code == 127 || code == 8) {
			s.stepDirectIntentByteLocked(byte(code))
		} else {
			s.directIntent.reset(intentOther)
		}
		return
	}
	for _, b := range p {
		if b == '\x1b' || len(s.directIntent.pasteMark) != 0 {
			s.directIntent.reset(intentOther)
			s.directIntent.pasteMark = append(s.directIntent.pasteMark, b)
			mark := "\x1b[200~"
			if s.directIntent.pasting {
				mark = "\x1b[201~"
			}
			for len(s.directIntent.pasteMark) != 0 {
				if string(s.directIntent.pasteMark) == mark {
					s.directIntent.pasting = !s.directIntent.pasting
					s.directIntent.pasteMark = nil
					break
				}
				if strings.HasPrefix(mark, string(s.directIntent.pasteMark)) {
					break
				}
				s.directIntent.pasteMark = s.directIntent.pasteMark[1:]
			}
			continue
		}
		if s.directIntent.pasting {
			s.directIntent.reset(intentOther)
			continue
		}
		s.stepDirectIntentByteLocked(b)
	}
}

func (s *Session) stepDirectIntentByteLocked(b byte) {
	switch b {
	case '\r', '\n':
		s.commitDirectIntentLocked()
	case 0x03, 0x15: // Ctrl+C / Ctrl+U 清空行
		s.directIntent.reset(intentEmpty)
		s.clearDirectArmedLocked()
	case 0x7f, 0x08: // Backspace / DEL
		switch s.directIntent.state {
		case intentEmpty:
			// 空行退格保持空行状态
		case intentR, intentS:
			s.directIntent.reset(intentEmpty)
		case intentRZ:
			s.directIntent.reset(intentR)
		case intentSZ:
			s.directIntent.reset(intentS)
		case intentRZArgs:
			if s.directIntent.argsUncertain || s.directIntent.argsLen <= 0 {
				s.directIntent.reset(intentOther)
			} else {
				s.directIntent.argsLen--
				if s.directIntent.argsLen == 0 {
					s.directIntent.reset(intentRZ)
				}
			}
		case intentSZArgs:
			if s.directIntent.argsUncertain || s.directIntent.argsLen <= 0 {
				s.directIntent.reset(intentOther)
			} else {
				s.directIntent.argsLen--
				if s.directIntent.argsLen == 0 {
					s.directIntent.reset(intentSZ)
				}
			}
		default:
			s.directIntent.reset(intentOther)
		}
	case ' ':
		switch s.directIntent.state {
		case intentEmpty:
			// 忽略前导空白
		case intentRZ:
			s.directIntent.state = intentRZArgs
			s.directIntent.argsLen = 1
			s.directIntent.argsUncertain = false
		case intentSZ:
			s.directIntent.state = intentSZArgs
			s.directIntent.argsLen = 1
			s.directIntent.argsUncertain = false
		case intentRZArgs, intentSZArgs:
			// 参数阶段仅计数，不保存内容
			s.directIntent.argsLen++
		default:
			s.directIntent.reset(intentOther)
		}
	case '\t':
		switch s.directIntent.state {
		case intentEmpty:
			// 忽略前导空白
		case intentRZ:
			s.directIntent.state = intentRZArgs
			s.directIntent.argsLen = 0
			s.directIntent.argsUncertain = true
		case intentSZ:
			s.directIntent.state = intentSZArgs
			s.directIntent.argsLen = 0
			s.directIntent.argsUncertain = true
		case intentRZArgs, intentSZArgs:
			// Tab 可能触发补全，无法可靠确认编辑长度，后续退格保守失效
			s.directIntent.argsUncertain = true
		default:
			s.directIntent.reset(intentOther)
		}
	default:
		switch s.directIntent.state {
		case intentEmpty:
			switch b {
			case 'r':
				s.directIntent.reset(intentR)
			case 's':
				s.directIntent.reset(intentS)
			default:
				s.directIntent.reset(intentOther)
			}
		case intentR:
			if b == 'z' {
				s.directIntent.reset(intentRZ)
			} else {
				s.directIntent.reset(intentOther)
			}
		case intentS:
			if b == 'z' {
				s.directIntent.reset(intentSZ)
			} else {
				s.directIntent.reset(intentOther)
			}
		case intentRZArgs, intentSZArgs:
			// 仅跟踪行尾可确认的字符长度，绝不记录参数内容；控制字符或非法字节保守失效。
			if (b >= 0x20 && b <= 0x7e) || (b >= 0xc2 && b <= 0xf4) {
				s.directIntent.argsLen++
			} else if b >= 0x80 && b <= 0xbf {
				// UTF-8 续字节不重复计入字符数
			} else {
				s.directIntent.reset(intentOther)
			}
		default:
			s.directIntent.reset(intentOther)
		}
	}
}

func (s *Session) commitDirectIntentLocked() {
	st := s.directIntent.state
	s.directIntent.reset(intentEmpty)
	if s.remote != nil || s.closed || s.onDirectTransfer == nil || s.active != nil || s.queued != nil || s.transfer != nil || s.direct != nil || s.paste != nil {
		return
	}
	if tty, ok := s.pasteTermios(); ok && tty.Lflag&syscall.ICANON != 0 && tty.Lflag&syscall.ECHO == 0 {
		return
	}
	switch st {
	case intentRZ, intentRZArgs:
		s.directArmed = &directArmedWindow{
			direction:   control.TransferUpload,
			expectFrame: 1, // ZRINIT
			expiresAt:   time.Now().Add(directArmedDuration),
		}
	case intentSZ, intentSZArgs:
		s.directArmed = &directArmedWindow{
			direction:   control.TransferDownload,
			expectFrame: 0, // ZRQINIT
			expiresAt:   time.Now().Add(directArmedDuration),
		}
	default:
		s.clearDirectArmedLocked()
	}
}

func (s *Session) clearDirectArmedLocked() {
	s.directArmed = nil
	if s.directSniffTimer != nil {
		s.directSniffTimer.Stop()
		s.directSniffTimer = nil
	}
	if len(s.directSniffBuf) > 0 {
		buf := s.directSniffBuf
		s.directSniffBuf = nil
		s.reinjectDirectNormalLocked(buf)
	}
}

func (s *Session) abortDirectLocked(reason string) {
	s.clearDirectArmedLocked()
	d := s.direct
	if d == nil {
		return
	}
	s.direct = nil
	d.abort(reason, true)
	if d.writing {
		d.resetWriteDeadline = true
		_ = s.pty.SetWriteDeadline(time.Now())
	}
}

func (d *directTransferSession) abort(reason string, peerExited bool) {
	d.mu.Lock()
	d.abortLocked(reason, peerExited)
	d.mu.Unlock()
	d.abortOnce.Do(func() {
		close(d.abortCh)
	})
	notifyChan(d.dataReady)
	notifyChan(d.spaceReady)
}

func (d *directTransferSession) abortLocked(reason string, peerExited bool) {
	d.aborted = true
	if peerExited {
		d.peerExited = true
	}
	if d.abortErr == nil {
		if reason != "" {
			d.abortErr = errors.New(reason)
		} else {
			d.abortErr = ErrTransferAborted
		}
	}
	if d.selTimer != nil {
		d.selTimer.Stop()
		d.selTimer = nil
	}
	if d.drainTimer != nil {
		d.drainTimer.Stop()
		d.drainTimer = nil
	}
	d.state = directDone
}

// processDirectOutput 仅由 Session.Read 协程调用；返回 (应交给普通解析的字节, 剩余字节, 是否已由免接入路径接管)。
func (s *Session) processDirectOutput(chunk []byte) (normal []byte, rest []byte, handled bool) {
	s.mu.Lock()
	d := s.direct
	armed := s.directArmed
	if s.remote != nil || s.active != nil || s.transfer != nil || s.closed {
		if armed != nil {
			flushed := append([]byte(nil), s.directSniffBuf...)
			s.directSniffBuf = nil
			s.directArmed = nil
			if s.directSniffTimer != nil {
				s.directSniffTimer.Stop()
				s.directSniffTimer = nil
			}
			s.mu.Unlock()
			if len(flushed) > 0 {
				return append(flushed, chunk...), nil, true
			}
			return nil, nil, false
		}
		if d == nil {
			s.mu.Unlock()
			return nil, nil, false
		}
	}
	s.mu.Unlock()

	if d != nil {
		return s.processActiveDirect(d, chunk)
	}
	if armed != nil {
		return s.processArmedDirect(armed, chunk)
	}
	return nil, nil, false
}

func (s *Session) processArmedDirect(armed *directArmedWindow, chunk []byte) ([]byte, []byte, bool) {
	s.mu.Lock()
	if s.directArmed != armed || time.Now().After(armed.expiresAt) || s.remote != nil || s.active != nil || s.transfer != nil || s.direct != nil {
		flushed := append([]byte(nil), s.directSniffBuf...)
		s.directSniffBuf = nil
		if s.directArmed == armed {
			s.directArmed = nil
		}
		if s.directSniffTimer != nil {
			s.directSniffTimer.Stop()
			s.directSniffTimer = nil
		}
		s.mu.Unlock()
		return append(flushed, chunk...), nil, true
	}
	if s.directSniffTimer != nil {
		s.directSniffTimer.Stop()
		s.directSniffTimer = nil
	}
	data := append(s.directSniffBuf, chunk...)
	s.directSniffBuf = nil

	var normalOut []byte
	for len(data) > 0 {
		star := bytes.IndexByte(data, '*')
		if star < 0 {
			normalOut = append(normalOut, data...)
			data = nil
			break
		}
		if star > 0 {
			normalOut = append(normalOut, data[:star]...)
			data = data[star:]
		}
		end, status := parseZmodemHeaderAt(data, armed.expectFrame, true)
		switch status {
		case hsValid:
			handshake := append([]byte(nil), data[:end]...)
			after := append([]byte(nil), data[end:]...)
			tokBytes := make([]byte, 12)
			_, _ = rand.Read(tokBytes)
			tok := hex.EncodeToString(tokBytes)
			d := &directTransferSession{
				session:     s,
				token:       tok,
				direction:   armed.direction,
				expectFrame: armed.expectFrame,
				state:       directAwaitSelection,
				initial:     handshake,
				dataReady:   make(chan struct{}, 1),
				spaceReady:  make(chan struct{}, 1),
				abortCh:     make(chan struct{}),
			}
			selLimit := s.directSelectionLimit
			if selLimit <= 0 {
				selLimit = directDefaultSelLimit
			}
			// 超时直接复用原子 CancelDirectOffer(tok)，避免检查与取消之间覆盖已进入 streaming 的会话。
			d.selTimer = time.AfterFunc(selLimit, func() {
				s.CancelDirectOffer(tok)
			})
			s.directArmed = nil
			s.direct = d
			handler := s.onDirectTransfer
			s.mu.Unlock()
			if handler != nil {
				go handler(DirectTransferOffer{
					Token:     tok,
					Direction: d.direction,
				})
			}
			return normalOut, after, true

		case hsNeedMore:
			if len(data) > directSniffMaxBytes {
				normalOut = append(normalOut, data[0])
				data = data[1:]
				continue
			}
			s.directSniffBuf = append([]byte(nil), data...)
			s.directSniffTimer = time.AfterFunc(directSniffFlushDelay, func() {
				s.flushStaleDirectCandidate(armed)
			})
			s.mu.Unlock()
			return normalOut, nil, true

		case hsInvalid:
			normalOut = append(normalOut, data[0])
			data = data[1:]
		}
	}
	s.mu.Unlock()
	return normalOut, nil, true
}

func (s *Session) flushStaleDirectCandidate(armed *directArmedWindow) {
	s.mu.Lock()
	if s.directArmed == armed && len(s.directSniffBuf) > 0 {
		buf := s.directSniffBuf
		s.directSniffBuf = nil
		s.directSniffTimer = nil
		s.reinjectDirectNormalLocked(buf)
	}
	s.mu.Unlock()
}

func (s *Session) processActiveDirect(d *directTransferSession, chunk []byte) ([]byte, []byte, bool) {
	d.mu.Lock()
	st := d.state
	d.mu.Unlock()

	switch st {
	case directAwaitSelection, directCancelling:
		// 严格只吸收本次期望方向的合法重复握手及其协议尾字节（CRLF/0x8a/XON/XOFF/BS/NUL），
		// 跨分片识别 5xCAN 与本地 Shell 恢复标记；一旦遇到任何普通终端文本（例如远端 rz/sz 超时返回 SSH 提示符），
		// 立刻保守作废本次等待/取消、将全部普通输出原样交回终端，并禁止后续迟到选择或取消写入 PTY。
		data := append(d.streamTail, chunk...)
		d.streamTail = nil
		for len(data) > 0 {
			// 跳过合法握手间的协议控制尾字节。
			if isDirectProtocolFiller(data[0]) {
				data = data[1:]
				continue
			}
			// 检测外层本地 Shell 恢复标记（可能跨分片）。
			if len(s.marker) > 0 && data[0] == s.marker[0] {
				if bytes.HasPrefix(data, s.marker) {
					s.invalidateActiveDirect(d, "远端连接已断开，等待中的握手已作废")
					return nil, data, true
				}
				if len(data) < len(s.marker) && bytes.HasPrefix(s.marker, data) {
					d.streamTail = append([]byte(nil), data...)
					return nil, nil, true
				}
			}
			// 检测跨分片 5xCAN 取消序列。
			if data[0] == 0x18 {
				cans := 0
				for cans < len(data) && data[cans] == 0x18 {
					cans++
				}
				if cans >= 5 {
					s.invalidateActiveDirect(d, "对端已取消或退出握手")
					after := trimCancelAckPrefix(data[cans:])
					return after, nil, true
				}
				if cans == len(data) {
					d.streamTail = append([]byte(nil), data...)
					return nil, nil, true
				}
				// 非 5xCAN 的孤立 0x18 视为异常输出，保守作废并归还。
				s.invalidateActiveDirect(d, "选择期间收到非握手输出，等待已作废")
				return data, nil, true
			}
			// 仅吸收匹配本次期望方向的合法重复握手（支持分片）。
			if data[0] == '*' {
				end, status := parseZmodemHeaderAt(data, d.expectFrame, true)
				switch status {
				case hsValid:
					data = data[end:]
					continue
				case hsNeedMore:
					if len(data) <= directSniffMaxBytes {
						d.streamTail = append([]byte(nil), data...)
						return nil, nil, true
					}
				}
			}
			// 任何其他普通文本或非期望帧（如远端 rz/sz 超时后的提示符或报错）：立即保守作废并完整交回终端。
			s.invalidateActiveDirect(d, "对端已退出握手并返回普通终端输出，本次选择已作废")
			return data, nil, true
		}
		return nil, nil, true

	case directStreaming:
		data := append(d.streamTail, chunk...)
		d.streamTail = nil
		if len(s.marker) > 0 {
			if idx := bytes.Index(data, s.marker); idx >= 0 {
				s.invalidateActiveDirect(d, "传输期间检测到本地 Shell 恢复标记（连接已断开）")
				return nil, data[idx:], true
			}
		}
		hold := 0
		if len(s.marker) > 0 {
			hold = partialSuffixMatch(data, s.marker)
		}
		if sendLen := len(data) - hold; sendLen > 0 {
			if !d.writeConsumer(data[:sendLen]) {
				return nil, data[sendLen:], true
			}
		}
		if hold > 0 {
			d.streamTail = append([]byte(nil), data[len(data)-hold:]...)
		}
		return nil, nil, true

	case directDraining:
		data := append(d.streamTail, chunk...)
		d.streamTail = nil
		trimmed := trimCancelAckPrefix(data)
		if len(trimmed) == 0 {
			return nil, nil, true
		}
		s.mu.Lock()
		if s.direct == d {
			s.direct = nil
		}
		s.mu.Unlock()
		d.mu.Lock()
		if d.drainTimer != nil {
			d.drainTimer.Stop()
			d.drainTimer = nil
		}
		d.state = directDone
		d.mu.Unlock()
		return trimmed, nil, true

	default:
		s.mu.Lock()
		if s.direct == d {
			s.direct = nil
		}
		s.mu.Unlock()
		return nil, chunk, true
	}
}

func (s *Session) invalidateActiveDirect(d *directTransferSession, reason string) {
	s.mu.Lock()
	if s.direct == d {
		s.direct = nil
	}
	if d.writing {
		d.resetWriteDeadline = true
		_ = s.pty.SetWriteDeadline(time.Now())
	}
	d.mu.Lock()
	d.abortLocked(reason, true)
	d.mu.Unlock()
	s.mu.Unlock()
	d.abortOnce.Do(func() {
		close(d.abortCh)
	})
	notifyChan(d.dataReady)
	notifyChan(d.spaceReady)
}

func isDirectProtocolFiller(b byte) bool {
	return b == '\r' || b == '\n' || b == 0x8a || b == 0x11 || b == 0x13 || b == 0x08 || b == 0x00
}

func trimCancelAckPrefix(b []byte) []byte {
	i := 0
	for i < len(b) && (b[i] == 0x18 || b[i] == 0x08) {
		i++
	}
	return b[i:]
}

func (d *directTransferSession) writeConsumer(p []byte) bool {
	for len(p) > 0 {
		d.mu.Lock()
		if d.state != directStreaming || d.aborted {
			d.mu.Unlock()
			return false
		}
		avail := demuxPipeLimit - len(d.buf)
		if avail > 0 {
			n := min(avail, len(p))
			d.buf = append(d.buf, p[:n]...)
			p = p[n:]
			d.mu.Unlock()
			notifyChan(d.dataReady)
			continue
		}
		d.mu.Unlock()
		select {
		case <-d.spaceReady:
		case <-d.abortCh:
			return false
		}
	}
	return true
}

// BeginDirectTransfer 校验本次握手令牌仍然有效后，原子地将免接入会话从等待选择切换到协议收发。
func (s *Session) BeginDirectTransfer(token string) (*DirectReservation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.pty == nil {
		return nil, errors.New("目标窗格已关闭")
	}
	if s.remote != nil {
		return nil, errors.New("会话已切换为已接入模式，本次免接入握手已作废")
	}
	d := s.direct
	if d == nil || d.token != token {
		return nil, errors.New("免接入握手已过期、取消或对端已返回普通提示符")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.state != directAwaitSelection || d.aborted || d.peerExited {
		if d.abortErr != nil {
			return nil, d.abortErr
		}
		return nil, errors.New("免接入握手已结束，无法启动传输")
	}
	if d.selTimer != nil {
		d.selTimer.Stop()
		d.selTimer = nil
	}
	d.state = directStreaming
	return &DirectReservation{session: s, direct: d}, nil
}

// CancelDirectOffer 在用户取消文件/目录选择或等待超时时原子作废等待中的握手；
// 若已进入 directStreaming 或对端已退出/断线，则直接返回不作任何改动也不写任何字节。
func (s *Session) CancelDirectOffer(token string) {
	s.mu.Lock()
	d := s.direct
	if d == nil || d.token != token {
		s.mu.Unlock()
		return
	}
	d.mu.Lock()
	if d.state != directAwaitSelection || d.aborted || d.peerExited || d.cancelSent || s.closed {
		d.mu.Unlock()
		s.mu.Unlock()
		return
	}
	if d.selTimer != nil {
		d.selTimer.Stop()
		d.selTimer = nil
	}
	d.state = directCancelling
	d.aborted = true
	if d.abortErr == nil {
		d.abortErr = ErrTransferAborted
	}
	d.mu.Unlock()
	s.mu.Unlock()

	d.abortOnce.Do(func() {
		close(d.abortCh)
	})
	notifyChan(d.dataReady)
	notifyChan(d.spaceReady)

	// 严格按 writeMu -> s.mu -> d.mu 复核绑定与对端状态，使用有界超时与短写循环写入取消序列，再启动 drainTimer。
	s.writeDirectCancelSeq(d, directCancelling, true)
}

func (s *Session) writeDirectCancelSeq(d *directTransferSession, expectState directState, enterDrainingAfter bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), directCancelTimeout)
	defer cancel()
	return s.writeDirectCancelSeqCtx(ctx, d, expectState, enterDrainingAfter)
}

func (s *Session) writeDirectCancelSeqCtx(ctx context.Context, d *directTransferSession, expectState directState, enterDrainingAfter bool) error {
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), directCancelTimeout)
		defer cancel()
	} else if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, directCancelTimeout)
		defer cancel()
	}

	stop := context.AfterFunc(ctx, func() {
		s.mu.Lock()
		if d.writing {
			d.resetWriteDeadline = true
			_ = s.pty.SetWriteDeadline(time.Now())
		}
		s.mu.Unlock()
	})
	defer stop()

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.mu.Lock()
	d.mu.Lock()
	ok := !s.closed && s.direct == d && d.state == expectState && !d.peerExited && !d.cancelSent && ctx.Err() == nil
	if ok {
		d.cancelSent = true
	}
	d.mu.Unlock()
	if !ok {
		if enterDrainingAfter && s.direct == d {
			d.mu.Lock()
			if d.state == expectState {
				d.state = directDone
				s.direct = nil
			}
			d.mu.Unlock()
		}
		s.mu.Unlock()
		return ErrTransferNotInProtocol
	}
	d.writing = true
	if dl, has := ctx.Deadline(); has {
		_ = s.pty.SetWriteDeadline(dl)
		d.resetWriteDeadline = true
	}
	s.mu.Unlock()

	remaining := directCancelSeq
	var writeErr error
	for len(remaining) > 0 {
		if err := ctx.Err(); err != nil {
			writeErr = err
			break
		}
		n, err := s.pty.Write(remaining)
		if n > 0 {
			remaining = remaining[n:]
		}
		if err != nil {
			writeErr = err
			break
		}
		if n == 0 {
			writeErr = io.ErrShortWrite
			break
		}
	}

	s.mu.Lock()
	d.writing = false
	if d.resetWriteDeadline {
		_ = s.pty.SetWriteDeadline(time.Time{})
		d.resetWriteDeadline = false
	}
	if enterDrainingAfter {
		d.mu.Lock()
		if s.direct == d && !s.closed && !d.peerExited && d.state == directCancelling {
			d.state = directDraining
			d.drainTimer = time.AfterFunc(directDrainTimeout, func() {
				s.mu.Lock()
				if s.direct == d {
					s.direct = nil
				}
				s.mu.Unlock()
				d.mu.Lock()
				d.state = directDone
				d.drainTimer = nil
				d.mu.Unlock()
			})
		} else {
			d.state = directDone
			if s.direct == d {
				s.direct = nil
			}
		}
		d.mu.Unlock()
	}
	s.mu.Unlock()
	return writeErr
}

// Read 先交付捕获到的首次有效握手帧，再持续读取免接入传输阶段的实时 PTY 字节。
func (r *DirectReservation) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	d := r.direct
	for {
		d.mu.Lock()
		if !d.initialConsumed && len(d.initial) > 0 {
			n := copy(p, d.initial)
			d.initial = d.initial[n:]
			if len(d.initial) == 0 {
				d.initialConsumed = true
			}
			d.mu.Unlock()
			return n, nil
		}
		if len(d.buf) > 0 && !d.aborted {
			n := copy(p, d.buf)
			d.buf = d.buf[n:]
			if len(d.buf) == 0 {
				d.buf = d.buf[:0]
			}
			d.mu.Unlock()
			notifyChan(d.spaceReady)
			return n, nil
		}
		if d.abortErr != nil {
			err := d.abortErr
			d.mu.Unlock()
			return 0, err
		}
		if d.state != directStreaming {
			d.mu.Unlock()
			return 0, io.EOF
		}
		d.mu.Unlock()
		select {
		case <-d.dataReady:
		case <-d.abortCh:
		}
	}
}

// CloseRead 仅停止本地消费端读取，不向远端写入任何协议或取消字节。
func (r *DirectReservation) CloseRead() {
	d := r.direct
	d.mu.Lock()
	if d.abortErr == nil && d.state == directStreaming {
		d.abortErr = io.EOF
	}
	d.mu.Unlock()
	notifyChan(d.dataReady)
	notifyChan(d.spaceReady)
}

// WriteTransfer 在持有写锁并复核免接入协议状态后向 PTY 写入协议字节。
func (r *DirectReservation) WriteTransfer(ctx context.Context, p []byte) error {
	if len(p) == 0 {
		return nil
	}
	s := r.session
	d := r.direct
	stop := context.AfterFunc(ctx, func() {
		s.mu.Lock()
		if d.writing {
			d.resetWriteDeadline = true
			_ = s.pty.SetWriteDeadline(time.Now())
		}
		s.mu.Unlock()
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
		d.mu.Lock()
		ok := !s.closed && s.direct == d && d.state == directStreaming && !d.aborted && !d.peerExited
		d.mu.Unlock()
		if !ok {
			s.mu.Unlock()
			s.writeMu.Unlock()
			return ErrTransferNotInProtocol
		}
		d.writing = true
		s.mu.Unlock()

		n, err := s.pty.Write(remaining)

		s.mu.Lock()
		d.writing = false
		if d.resetWriteDeadline {
			_ = s.pty.SetWriteDeadline(time.Time{})
			d.resetWriteDeadline = false
		}
		s.mu.Unlock()
		s.writeMu.Unlock()

		if n > 0 {
			remaining = remaining[n:]
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

// WriteTransferCancel 至多向仍在协议阶段的免接入对端发送一次取消序列，遵守 ctx 与有界超时并处理短写。
func (r *DirectReservation) WriteTransferCancel(ctx context.Context) error {
	return r.session.writeDirectCancelSeqCtx(ctx, r.direct, directStreaming, false)
}

// Finish 结束本次免接入占用，将协议终帧后紧邻的普通输出送回正常解析链路（唤醒阻塞中的 Session.Read）并恢复人工输入。
func (r *DirectReservation) Finish(completed bool, trailing []byte) {
	if r == nil {
		return
	}
	r.releaseOnce.Do(func() {
		s := r.session
		d := r.direct
		s.mu.Lock()
		d.mu.Lock()
		var leftover []byte
		if completed {
			leftover = append(leftover, trailing...)
			if len(d.buf) > 0 {
				leftover = append(leftover, d.buf...)
				d.buf = nil
			}
			d.state = directDone
			if s.direct == d {
				s.direct = nil
			}
		} else {
			d.aborted = true
			if d.abortErr == nil {
				d.abortErr = ErrTransferAborted
			}
			if s.direct == d && !s.closed && !d.peerExited {
				d.state = directDraining
				d.drainTimer = time.AfterFunc(directDrainTimeout, func() {
					s.mu.Lock()
					if s.direct == d {
						s.direct = nil
					}
					s.mu.Unlock()
					d.mu.Lock()
					d.state = directDone
					d.drainTimer = nil
					d.mu.Unlock()
				})
			} else {
				d.state = directDone
				if s.direct == d {
					s.direct = nil
				}
			}
		}
		d.mu.Unlock()
		d.abortOnce.Do(func() {
			close(d.abortCh)
		})
		notifyChan(d.dataReady)
		notifyChan(d.spaceReady)
		if len(leftover) > 0 {
			s.reinjectDirectNormalLocked(leftover)
		}
		s.reportBlockedInput()
		s.mu.Unlock()
	})
}
