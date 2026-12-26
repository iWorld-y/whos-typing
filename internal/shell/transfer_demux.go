// 本文件实现按请求随机标记与合法 ZMODEM 握手启用的 PTY 输出分流器，
// 并将“停止协议写入/释放预留”与“被动吸收迟到协议帧直到可信结束”解耦。
package shell

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"strconv"
	"sync"
)

const (
	demuxPipeLimit      = 256 << 10 // 256 KiB 有界流缓冲，慢端触发背压。
	demuxHandshakeLimit = 4 << 10   // 握手阶段最大允许缓冲。
)

type demuxState uint8

const (
	demuxWaitBegin demuxState = iota
	demuxWaitHandshake
	demuxStreaming
	demuxDraining // 取消/接管/StopDemux/Release 后继续被动吸收迟到帧，直到 WT-ZM-END 或 Shell 标记出现。
	demuxDone
)

// DemuxStream 为 ZMODEM 协调器提供来自远端 PTY 的单向协议字节流及工具退出态。
type DemuxStream struct {
	demux *transferDemux
}

// Read 从有界分流缓冲读取协议字节；工具退出并排空后返回 io.EOF。
func (d *DemuxStream) Read(p []byte) (int, error) {
	return d.demux.readConsumer(p)
}

// WaitHandshake 等待对端输出合法的预期 ZMODEM 初始帧头。
func (d *DemuxStream) WaitHandshake(ctx context.Context) error {
	select {
	case <-d.demux.hsReady:
		d.demux.mu.Lock()
		err := d.demux.hsErr
		d.demux.mu.Unlock()
		return err
	case <-d.demux.abortCh:
		d.demux.mu.Lock()
		err := d.demux.abortErr
		if d.demux.hsErr != nil {
			err = d.demux.hsErr
		}
		d.demux.mu.Unlock()
		if err == nil {
			err = errors.New("等待 ZMODEM 握手前传输已结束")
		}
		return err
	case <-d.demux.stopCh:
		d.demux.mu.Lock()
		err := d.demux.abortErr
		if d.demux.hsErr != nil {
			err = d.demux.hsErr
		}
		d.demux.mu.Unlock()
		if err == nil {
			err = errors.New("等待 ZMODEM 握手前传输已结束")
		}
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ToolExit 返回远端收发工具通过结束标记报告的退出码。
func (d *DemuxStream) ToolExit() (int, bool) {
	d.demux.mu.Lock()
	defer d.demux.mu.Unlock()
	return d.demux.toolExitCode, d.demux.toolExited
}

// Close 结束消费端读取并进入被动吸收迟到帧状态，不提前向普通解析放行未结束的协议字节。
func (d *DemuxStream) Close() {
	d.demux.abort("传输已取消")
}

type transferDemux struct {
	nonce        string
	expectFrame  uint8
	remote       *remoteSession
	beginMarker  []byte
	endPrefix    []byte
	localMarker  []byte
	remoteMarker []byte

	// 仅在 Session.Read 单协程中修改的解析状态。
	state      demuxState
	beginTail  []byte
	hsBuf      []byte
	streamTail []byte

	mu           sync.Mutex
	activeProto  bool // 仅合法握手后为 true，遇到 WT-ZM-END/abort/stop 立即置 false。
	draining     bool // 已经过 WT-ZM-BEGIN 且尚未到达 demuxDone，需要持续被动吸收迟到帧。
	done         bool
	aborted      bool
	buf          []byte
	eof          bool
	abortErr     error
	hsErr        error
	toolExited   bool
	toolExitCode int
	dataReady    chan struct{}
	spaceReady   chan struct{}
	hsReady      chan struct{}
	hsOnce       sync.Once
	abortCh      chan struct{}
	abortOnce    sync.Once
	stopCh       chan struct{}
	stopOnce     sync.Once
}

func newTransferDemux(nonce string, expectFrame uint8, remote *remoteSession, localMarker, remoteMarker []byte) *transferDemux {
	return &transferDemux{
		nonce:        nonce,
		expectFrame:  expectFrame,
		remote:       remote,
		beginMarker:  []byte("\x1eWT-ZM-BEGIN:" + nonce + "\x1f"),
		endPrefix:    []byte("\x1eWT-ZM-END:" + nonce + ":"),
		localMarker:  append([]byte(nil), localMarker...),
		remoteMarker: append([]byte(nil), remoteMarker...),
		state:        demuxWaitBegin,
		dataReady:    make(chan struct{}, 1),
		spaceReady:   make(chan struct{}, 1),
		hsReady:      make(chan struct{}),
		abortCh:      make(chan struct{}),
		stopCh:       make(chan struct{}),
	}
}

// StartDemux 在发起远端 sz/rz 之前按随机标记启用 PTY 输出分流。
func (r *TransferReservation) StartDemux(nonce string, expectFrame uint8) (*DemuxStream, error) {
	s := r.session
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkTransferBoundLocked(r.state); err != nil {
		return nil, err
	}
	if r.state.demux != nil {
		s.detachDemuxToDrainingLocked(r.state.demux, "替换旧分流器")
	}
	var remoteMarker []byte
	if r.state.remote != nil {
		remoteMarker = r.state.remote.marker
	}
	d := newTransferDemux(nonce, expectFrame, r.state.remote, s.marker, remoteMarker)
	r.state.demux = d
	return &DemuxStream{demux: d}, nil
}

// StopDemux 停止当前主动协议收发；若对端尚未见到 WT-ZM-END，则解耦到 s.drainingDemux 继续被动吸收迟到帧。
func (r *TransferReservation) StopDemux() {
	s := r.session
	s.mu.Lock()
	if r.state.demux != nil {
		s.detachDemuxToDrainingLocked(r.state.demux, "停止协议分流")
		r.state.demux = nil
	}
	s.mu.Unlock()
}

// detachDemuxToDrainingLocked 由持有 s.mu 的调用方调用。
// 若分流器尚未完成（demuxDone），立即中止消费与协议写入并挂载到 s.drainingDemux，直至收到可信结束或会话恢复/断线。
func (s *Session) detachDemuxToDrainingLocked(d *transferDemux, reason string) {
	if d == nil {
		return
	}
	d.abort(reason)
	if d.isDone() || s.closed {
		d.stop()
		return
	}
	if s.drainingDemux != nil && s.drainingDemux != d {
		s.drainingDemux.stop()
	}
	s.drainingDemux = d
}

// clearDrainingDemuxLocked 在关闭或显式恢复远端接入时彻底移除被动吸收器。
func (s *Session) clearDrainingDemuxLocked() {
	if s.drainingDemux != nil {
		s.drainingDemux.stop()
		s.drainingDemux = nil
	}
}

// clearDrainingDemuxForRemoteLocked 在对应远端连接断开或退出时移除其被动吸收器。
func (s *Session) clearDrainingDemuxForRemoteLocked(remote *remoteSession) {
	if s.drainingDemux != nil && (remote == nil || s.drainingDemux.remote == remote) {
		s.drainingDemux.stop()
		s.drainingDemux = nil
	}
}

func (d *transferDemux) inProtocol() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.activeProto && !d.eof && !d.aborted && !d.done && !d.isStopped()
}

func (d *transferDemux) isActivelyDraining() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.draining && !d.done && !d.isStopped()
}

func (d *transferDemux) isDone() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.done
}

func (d *transferDemux) setInProtocol(v bool) {
	d.mu.Lock()
	d.activeProto = v
	if v {
		d.draining = true
	}
	d.mu.Unlock()
}

func (d *transferDemux) setDraining() {
	d.mu.Lock()
	d.draining = true
	d.mu.Unlock()
}

func (d *transferDemux) signalHandshake(err error) {
	d.hsOnce.Do(func() {
		d.mu.Lock()
		d.hsErr = err
		d.mu.Unlock()
		close(d.hsReady)
	})
}

func (d *transferDemux) finishEOF(code int, exited bool) {
	d.mu.Lock()
	d.activeProto = false
	d.draining = false
	d.done = true
	d.eof = true
	if exited {
		d.toolExited = true
		d.toolExitCode = code
	}
	d.mu.Unlock()
	notifyChan(d.dataReady)
	notifyChan(d.spaceReady)
}

// abortAndFinish 在主动握手/传输阶段检测到可信终端恢复标记（如外层本地 Shell 提示符或远端工具已异常退出）时，
// 原子停止协议写入与消费并标记分流结束，立即将标记及其后普通输出交回 Session.parse。
func (d *transferDemux) abortAndFinish(reason string) {
	d.mu.Lock()
	d.activeProto = false
	d.draining = false
	d.done = true
	d.aborted = true
	d.eof = true
	if d.abortErr == nil {
		if reason != "" {
			d.abortErr = errors.New(reason)
		} else {
			d.abortErr = ErrTransferAborted
		}
	}
	err := d.abortErr
	d.mu.Unlock()
	d.signalHandshake(err)
	d.abortOnce.Do(func() {
		close(d.abortCh)
	})
	notifyChan(d.dataReady)
	notifyChan(d.spaceReady)
}

// abort 立即禁止协议写入与消费，但保持被动吸收迟到帧直到收到 WT-ZM-END / Shell 标记或 stop()。
func (d *transferDemux) abort(reason string) {
	d.mu.Lock()
	d.activeProto = false
	d.aborted = true
	if d.abortErr == nil {
		if reason != "" {
			d.abortErr = errors.New(reason)
		} else {
			d.abortErr = ErrTransferAborted
		}
	}
	err := d.abortErr
	d.mu.Unlock()
	d.signalHandshake(err)
	d.abortOnce.Do(func() {
		close(d.abortCh)
	})
	notifyChan(d.dataReady)
	notifyChan(d.spaceReady)
}

func (d *transferDemux) stop() {
	d.mu.Lock()
	d.activeProto = false
	d.draining = false
	d.done = true
	d.mu.Unlock()
	d.abortOnce.Do(func() {
		close(d.abortCh)
	})
	d.stopOnce.Do(func() {
		close(d.stopCh)
	})
	notifyChan(d.dataReady)
	notifyChan(d.spaceReady)
}

func notifyChan(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (d *transferDemux) isStopped() bool {
	select {
	case <-d.stopCh:
		return true
	default:
		return false
	}
}

func (d *transferDemux) isAborted() bool {
	select {
	case <-d.abortCh:
		return true
	default:
		return false
	}
}

func (d *transferDemux) writeConsumer(p []byte) bool {
	for len(p) > 0 {
		d.mu.Lock()
		if d.eof || d.aborted || d.isStopped() {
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
		case <-d.stopCh:
			return false
		}
	}
	return true
}

func (d *transferDemux) readConsumer(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		d.mu.Lock()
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
		if d.eof || d.isStopped() {
			d.mu.Unlock()
			return 0, io.EOF
		}
		d.mu.Unlock()
		select {
		case <-d.dataReady:
		case <-d.abortCh:
		case <-d.stopCh:
		}
	}
}

// feedOutput 在普通标记解析之前按请求启用主动分流，或在取消/接管/释放后通过 s.drainingDemux 被动吸收迟到帧。
// 只在 Session.Read 协程调用。
func (s *Session) feedOutput(chunk []byte) {
	for len(chunk) > 0 {
		s.mu.Lock()
		var d *transferDemux
		var fromDraining bool
		if s.transfer != nil && s.transfer.demux != nil {
			d = s.transfer.demux
		} else if s.drainingDemux != nil {
			d = s.drainingDemux
			fromDraining = true
		}
		s.mu.Unlock()
		if d == nil || d.state == demuxDone || d.isStopped() {
			if fromDraining {
				s.mu.Lock()
				if s.drainingDemux == d {
					s.drainingDemux = nil
				}
				s.mu.Unlock()
			}
			if normal, rest, handled := s.processDirectOutput(chunk); handled {
				if len(normal) > 0 {
					s.readBuf = append(s.readBuf, normal...)
					s.parse(false)
				}
				chunk = rest
				continue
			}
			s.readBuf = append(s.readBuf, chunk...)
			s.parse(false)
			return
		}
		normal, rest := d.process(chunk)
		if d.state == demuxDone {
			s.mu.Lock()
			if s.drainingDemux == d {
				s.drainingDemux = nil
			}
			s.mu.Unlock()
		}
		if len(normal) > 0 {
			s.readBuf = append(s.readBuf, normal...)
			s.parse(false)
		}
		chunk = rest
	}
}

// process 处理一批原始 PTY 字节，返回应交给普通解析的字节以及尚需继续处理的剩余字节。
func (d *transferDemux) process(chunk []byte) (normal []byte, rest []byte) {
	switch d.state {
	case demuxWaitBegin:
		data := append(d.beginTail, chunk...)
		d.beginTail = nil
		if idx := bytes.Index(data, d.beginMarker); idx >= 0 {
			normal = data[:idx]
			after := data[idx+len(d.beginMarker):]
			d.setDraining()
			if d.isAborted() {
				d.state = demuxDraining
			} else {
				d.state = demuxWaitHandshake
			}
			return normal, after
		}
		keep := partialSuffixMatch(data, d.beginMarker)
		if keep > 0 {
			d.beginTail = append([]byte(nil), data[len(data)-keep:]...)
		}
		return data[:len(data)-keep], nil

	case demuxWaitHandshake:
		if d.isAborted() {
			d.state = demuxDraining
			data := append(d.hsBuf, chunk...)
			d.hsBuf = nil
			return nil, data
		}
		d.hsBuf = append(d.hsBuf, chunk...)
		if _, endIdx, code, ok := findEndMarker(d.hsBuf, d.endPrefix); ok {
			d.state = demuxDone
			d.signalHandshake(fmt.Errorf("对端工具在完成 ZMODEM 握手前退出（退出码 %d）", code))
			d.finishEOF(code, true)
			after := append([]byte(nil), d.hsBuf[endIdx+1:]...)
			d.hsBuf = nil
			return nil, after
		}
		// 主动握手等待期间若远端连接突然断开（出现外层本地 Shell 标记）或远端工具异常退出回到原 Bash 标记，
		// 立即结束分流、禁止后续协议/取消写入，并保留从该标记起的全部普通输出交回 Session.parse。
		if mIdx := findRecoveryMarker(d.hsBuf, d.localMarker, d.remoteMarker); mIdx >= 0 {
			d.state = demuxDone
			d.abortAndFinish("等待 ZMODEM 握手期间远端连接已断开或工具已异常退出")
			after := append([]byte(nil), d.hsBuf[mIdx:]...)
			d.hsBuf = nil
			return nil, after
		}
		start, _, status := scanInitialZmodemHeader(d.hsBuf, d.expectFrame)
		switch status {
		case hsValid:
			d.state = demuxStreaming
			d.setInProtocol(true)
			d.signalHandshake(nil)
			payload := append([]byte(nil), d.hsBuf[start:]...)
			d.hsBuf = nil
			return nil, payload
		case hsInvalid:
			d.state = demuxDraining
			d.abort("检测到无效或伪造的 ZMODEM 握手帧")
			leftover := append([]byte(nil), d.hsBuf...)
			d.hsBuf = nil
			return nil, leftover
		case hsNeedMore:
			if len(d.hsBuf) > demuxHandshakeLimit {
				d.state = demuxDraining
				d.abort("等待 ZMODEM 握手超出缓冲上限")
				leftover := append([]byte(nil), d.hsBuf...)
				d.hsBuf = nil
				return nil, leftover
			}
			return nil, nil
		}

	case demuxStreaming:
		data := append(d.streamTail, chunk...)
		d.streamTail = nil
		endStart, endIdx, code, hasEnd := findEndMarker(data, d.endPrefix)
		recIdx := findRecoveryMarker(data, d.localMarker, d.remoteMarker)
		if hasEnd && (recIdx < 0 || endStart <= recIdx) {
			if endStart > 0 && !d.isAborted() {
				d.writeConsumer(data[:endStart])
			}
			d.state = demuxDone
			d.finishEOF(code, true)
			return nil, data[endIdx+1:]
		}
		if recIdx >= 0 {
			// 传输中途 SSH 断线或远端工具无 WT-ZM-END 退出：绝不把恢复标记送入协议流，
			// 立即终止传输与协议写权限，并将恢复标记及后续普通输出交回普通解析。
			d.state = demuxDone
			d.abortAndFinish("ZMODEM 传输期间检测到终端恢复标记（远端连接已断开或工具异常退出）")
			return nil, data[recIdx:]
		}
		if d.isAborted() {
			d.state = demuxDraining
			return nil, data
		}
		hold := holdTailForDraining(data, d.endPrefix, d.localMarker, d.remoteMarker)
		if idx := len(data) - hold; idx > 0 {
			if !d.writeConsumer(data[:idx]) {
				d.state = demuxDraining
				if hold > 0 {
					d.streamTail = append([]byte(nil), data[len(data)-hold:]...)
				}
				return nil, nil
			}
		}
		if hold > 0 {
			d.streamTail = append([]byte(nil), data[len(data)-hold:]...)
		}
		return nil, nil

	case demuxDraining:
		// 丢弃所有中止/接管/取消后的迟到协议字节，直到收到 WT-ZM-END，或远端/本地 Shell 标记（断线/强杀恢复）。
		data := append(d.streamTail, chunk...)
		d.streamTail = nil
		if _, endIdx, code, ok := findEndMarker(data, d.endPrefix); ok {
			d.state = demuxDone
			d.finishEOF(code, true)
			return nil, data[endIdx+1:]
		}
		if mIdx := findRecoveryMarker(data, d.localMarker, d.remoteMarker); mIdx >= 0 {
			d.state = demuxDone
			d.finishEOF(0, false)
			// 从 Shell 标记处交回普通解析，保证尾随提示符/断线通知只交回一次且不含之前的协议字节。
			return nil, data[mIdx:]
		}
		hold := holdTailForDraining(data, d.endPrefix, d.localMarker, d.remoteMarker)
		if hold > 0 {
			d.streamTail = append([]byte(nil), data[len(data)-hold:]...)
		}
		return nil, nil
	}
	return chunk, nil
}

func findRecoveryMarker(data, localMarker, remoteMarker []byte) int {
	pos := -1
	for _, m := range [][]byte{localMarker, remoteMarker} {
		if len(m) == 0 {
			continue
		}
		if idx := bytes.Index(data, m); idx >= 0 && (pos < 0 || idx < pos) {
			pos = idx
		}
	}
	return pos
}

func holdTailForDraining(data, endPrefix, localMarker, remoteMarker []byte) int {
	hold := holdTailForEndMarker(data, endPrefix)
	for _, m := range [][]byte{localMarker, remoteMarker} {
		if len(m) == 0 {
			continue
		}
		if n := partialSuffixMatch(data, m); n > hold {
			hold = n
		}
	}
	return hold
}

func findEndMarker(data, prefix []byte) (startIdx, endIdx, code int, ok bool) {
	idx := bytes.Index(data, prefix)
	if idx < 0 {
		return -1, -1, 0, false
	}
	after := data[idx+len(prefix):]
	term := bytes.IndexByte(after, 0x1f)
	if term < 0 {
		return -1, -1, 0, false
	}
	parsed, err := strconv.Atoi(string(after[:term]))
	if err != nil || parsed < 0 || parsed > 255 {
		return -1, -1, 0, false
	}
	return idx, idx + len(prefix) + term, parsed, true
}

func holdTailForEndMarker(data, prefix []byte) int {
	if idx := bytes.Index(data, prefix); idx >= 0 {
		if len(data)-idx <= len(prefix)+16 {
			return len(data) - idx
		}
	}
	return partialSuffixMatch(data, prefix)
}

func partialSuffixMatch(data, marker []byte) int {
	maxN := min(len(data), len(marker)-1)
	for n := maxN; n > 0; n-- {
		if bytes.Equal(data[len(data)-n:], marker[:n]) {
			return n
		}
	}
	return 0
}

type hsScanStatus uint8

const (
	hsNeedMore hsScanStatus = iota
	hsValid
	hsInvalid
)

// parseZmodemHeaderAt 检查从 buf[0]（必为 '*'）起始是否构成合法 ZMODEM 帧头并校验 CRC 与帧类型。
// 当 requireHexCRLF 为 true 时，ZHEX 帧头须收齐行结束符（CR+LF/0x8a 或 LF/0x8a）及可选 XON 后才放行。
func parseZmodemHeaderAt(buf []byte, expectFrame uint8, requireHexCRLF bool) (end int, status hsScanStatus) {
	if len(buf) == 0 || buf[0] != '*' {
		return 0, hsInvalid
	}
	j := 0
	for j < len(buf) && buf[j] == '*' {
		j++
		if j > 8 {
			return 0, hsInvalid
		}
	}
	if j == len(buf) {
		return 0, hsNeedMore
	}
	if buf[j] != 0x18 {
		return 0, hsInvalid
	}
	if j+1 >= len(buf) {
		return 0, hsNeedMore
	}
	switch buf[j+1] {
	case 'B':
		if j < 2 {
			return 0, hsInvalid
		}
		hexStart := j + 2
		if len(buf) < hexStart+14 {
			return 0, hsNeedMore
		}
		var raw [7]byte
		if _, err := hex.Decode(raw[:], buf[hexStart:hexStart+14]); err != nil {
			return 0, hsInvalid
		}
		wantCRC := uint16(raw[5])<<8 | uint16(raw[6])
		if zmodemCRC16(raw[:5]) != wantCRC {
			return 0, hsInvalid
		}
		if expectFrame != 0xff && raw[0] != expectFrame {
			return 0, hsInvalid
		}
		pos := hexStart + 14
		if !requireHexCRLF {
			return pos, hsValid
		}
		if pos >= len(buf) {
			return 0, hsNeedMore
		}
		switch buf[pos] {
		case '\r':
			pos++
			if pos >= len(buf) {
				return 0, hsNeedMore
			}
			if buf[pos] != '\n' && buf[pos] != 0x8a {
				return 0, hsInvalid
			}
			pos++
		case '\n', 0x8a:
			pos++
		default:
			return 0, hsInvalid
		}
		if pos < len(buf) && buf[pos] == 0x11 {
			pos++
		}
		return pos, hsValid

	case 'A':
		raw, consumed, ok, needMore := decodeZDLEBytes(buf[j+2:], 7)
		if needMore {
			return 0, hsNeedMore
		}
		if !ok {
			return 0, hsInvalid
		}
		wantCRC := uint16(raw[5])<<8 | uint16(raw[6])
		if zmodemCRC16(raw[:5]) != wantCRC {
			return 0, hsInvalid
		}
		if expectFrame != 0xff && raw[0] != expectFrame {
			return 0, hsInvalid
		}
		return j + 2 + consumed, hsValid

	case 'C':
		raw, consumed, ok, needMore := decodeZDLEBytes(buf[j+2:], 9)
		if needMore {
			return 0, hsNeedMore
		}
		if !ok {
			return 0, hsInvalid
		}
		wantCRC := uint32(raw[5]) | uint32(raw[6])<<8 | uint32(raw[7])<<16 | uint32(raw[8])<<24
		if crc32.ChecksumIEEE(raw[:5]) != wantCRC {
			return 0, hsInvalid
		}
		if expectFrame != 0xff && raw[0] != expectFrame {
			return 0, hsInvalid
		}
		return j + 2 + consumed, hsValid
	default:
		return 0, hsInvalid
	}
}

func scanInitialZmodemHeader(buf []byte, expectFrame uint8) (start, end int, status hsScanStatus) {
	for i := 0; i < len(buf); i++ {
		if buf[i] != '*' {
			continue
		}
		// 跳过紧跟非 ZDLE/非 '*' 的普通星号文本。
		j := i
		for j < len(buf) && buf[j] == '*' {
			j++
		}
		if j < len(buf) && buf[j] != 0x18 {
			continue
		}
		e, st := parseZmodemHeaderAt(buf[i:], expectFrame, false)
		if st == hsInvalid && j-i < 2 && j+1 < len(buf) && buf[j+1] == 'B' {
			continue
		}
		return i, i + e, st
	}
	return 0, 0, hsNeedMore
}

func decodeZDLEBytes(src []byte, count int) (out []byte, consumed int, ok bool, needMore bool) {
	out = make([]byte, 0, count)
	for i := 0; i < len(src) && len(out) < count; i++ {
		b := src[i]
		if b == 0x11 || b == 0x13 || b == 0x91 || b == 0x93 {
			continue
		}
		if b == 0x18 {
			if i+1 >= len(src) {
				return nil, 0, false, true
			}
			i++
			c := src[i]
			switch {
			case c == 'l':
				out = append(out, 0x7f)
			case c == 'm':
				out = append(out, 0xff)
			case c&0x60 == 0x40:
				out = append(out, c^0x40)
			default:
				return nil, 0, false, false
			}
		} else {
			out = append(out, b)
		}
		consumed = i + 1
	}
	if len(out) < count {
		return nil, 0, false, true
	}
	return out, consumed, true, false
}

func zmodemCRC16(data []byte) uint16 {
	var crc uint16
	for _, b := range data {
		crc ^= uint16(b) << 8
		for range 8 {
			if crc&0x8000 != 0 {
				crc = (crc << 1) ^ 0x1021
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}
