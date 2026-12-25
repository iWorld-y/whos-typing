package shell

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/egoist/mygo/ui"
	"whos-typing/internal/hostidentity"
)

func buildHexHeader(frameType uint8, pos [4]byte) []byte {
	raw := [5]byte{frameType, pos[0], pos[1], pos[2], pos[3]}
	crc := zmodemCRC16(raw[:])
	full := [7]byte{raw[0], raw[1], raw[2], raw[3], raw[4], byte(crc >> 8), byte(crc)}
	var out bytes.Buffer
	out.WriteString("**\x18B")
	out.WriteString(hex.EncodeToString(full[:]))
	out.WriteString("\r\n\x11")
	return out.Bytes()
}

func TestTransferReserveConflictAndIdentityCheck(t *testing.T) {
	f := remoteFixture(t)
	// 未接入远端 Bash 时禁止预留。
	if _, err := f.s.ReserveTransfer("req-unattached", true); err == nil {
		t.Fatal("未接入远端 Bash 时应拒绝预留")
	}
	attachFixture(t, f)
	waitRemoteReady(t, f)

	// 正常预留，且冲突的第二次预留立即失败，不改变第一次预留状态。
	res, err := f.s.ReserveTransfer("req-1", true)
	if err != nil {
		t.Fatalf("预留失败: %v", err)
	}
	if f.s.ControlOwner() != ControlAgent {
		t.Fatalf("CLI 传输预留应取得 Agent 控制权，实际 %v", f.s.ControlOwner())
	}
	if _, err := f.s.ReserveTransfer("req-2", true); err == nil {
		t.Fatal("重复预留应立即拒绝")
	}

	// 实时身份核验：匹配实际主机名应通过，不匹配应拒绝。
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	id, err := res.VerifyIdentity(ctx, "", false)
	if err != nil {
		t.Fatalf("实时核验失败: %v", err)
	}
	if id.Status != "verified" || (id.Hostname == "" && len(id.IPs) == 0) {
		t.Fatalf("实时身份无效: %+v", id)
	}
	if _, err := res.VerifyIdentity(ctx, "definitely-wrong-host.invalid", false); err == nil {
		t.Fatal("期望主机不匹配时应拒绝")
	}
	// 伪造初始观测为另一台主机，核验应检测到主机变化。
	res.state.initialIdentity = hostidentity.Observe("remote_attach", "other-host.local", "", "otheruser", "/tmp")
	if _, err := res.VerifyIdentity(ctx, "", false); err == nil || !strings.Contains(err.Error(), "变化") {
		t.Fatalf("主机变化时应拒绝: %v", err)
	}
	// 首次观测未知且要求明确期望主机时，未提供 expect 应拒绝。
	res.state.initialIdentity = hostidentity.Unknown("remote_attach")
	if _, err := res.VerifyIdentity(ctx, "", true); err == nil {
		t.Fatal("首次观测不足且未提供期望主机时应拒绝")
	}
	res.Release(false)

	// 回滚释放后应恢复原控制方（ControlHuman），且无残留预留。
	if f.s.ControlOwner() != ControlHuman {
		t.Fatalf("冲突回滚后应恢复 ControlHuman，实际 %v", f.s.ControlOwner())
	}
	// 有未提交输入时禁止预留。
	if f.s.OnKey(0, ui.KeyA) {
		t.Fatal("空闲人类控制下按键不应被阻断")
	}
	if _, err := f.s.Write([]byte("a")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.ReserveTransfer("req-dirty", true); err == nil {
		t.Fatal("有未提交人工输入时应拒绝预留")
	}
}

func TestTransferInputProtectionAndTakeOverInterruptsBlockingWrite(t *testing.T) {
	f1 := remoteFixture(t)
	attachFixture(t, f1)
	waitRemoteReady(t, f1)

	f2 := remoteFixture(t)
	attachFixture(t, f2)
	waitRemoteReady(t, f2)

	// 暂停空闲交还验证：缩短模拟时钟不触发自动交还。
	idleFired := make(chan struct{}, 1)
	f1.s.mu.Lock()
	f1.s.idleAfter = func(d time.Duration, fn func()) func() {
		timer := time.AfterFunc(10*time.Millisecond, func() {
			fn()
			select {
			case idleFired <- struct{}{}:
			default:
			}
		})
		return func() { timer.Stop() }
	}
	f1.s.mu.Unlock()

	res, err := f1.s.ReserveTransfer("req-prot", true)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Release(true)

	// 传输期间禁止按键、粘贴、命令、接入和主动交还。
	if !f1.s.OnKey(0, ui.KeyX) {
		t.Fatal("传输期间普通按键应被阻断")
	}
	if !f1.s.OnPaste() {
		t.Fatal("传输期间人工粘贴应被阻断")
	}
	if _, err := f1.s.StartCommand("echo nope", nil, false); err == nil {
		t.Fatal("传输期间不应允许执行命令")
	}
	if err := f1.s.PasteText(context.Background(), "hello", func() PasteTarget { return PasteTarget{Mode: PastePlain} }, func(context.Context) error { return nil }); err == nil {
		t.Fatal("传输期间不应允许 CLI 粘贴")
	}
	if err := f1.s.ReleaseControl(); err == nil {
		t.Fatal("传输期间不应允许主动交还控制权")
	}
	select {
	case <-idleFired:
		t.Fatal("传输期间不应触发空闲交还")
	case <-time.After(40 * time.Millisecond):
	}

	// 另一个会话应完全不受影响。
	otherCtx, otherCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer otherCancel()
	otherRes := f2.s.Execute(otherCtx, "printf OTHER_OK")
	if otherRes.Err != nil || otherRes.ExitCode != 0 {
		t.Fatalf("其他窗格应正常执行命令: %+v", otherRes)
	}
	if otherRes.Output != nil {
		_ = otherRes.Output.Close()
		_ = os.Remove(otherRes.Output.Name())
	}

	// 模拟阻塞的 PTY 写入，验证 TakeOver 立即打断并不补发任何数据或 Ctrl+C。
	rPipe, wPipe, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer rPipe.Close()
	wFile, err := pollableMaster(wPipe)
	if err != nil {
		_ = wPipe.Close()
		t.Fatal(err)
	}
	defer wFile.Close()
	// 填满内核管道缓冲使后续 Write 阻塞。
	fill := bytes.Repeat([]byte("A"), 4096)
	_ = wFile.SetWriteDeadline(time.Now().Add(50 * time.Millisecond))
	for {
		if _, err := wFile.Write(fill); err != nil {
			break
		}
	}
	_ = wFile.SetWriteDeadline(time.Time{})

	sBlock := &Session{
		pty:    wFile,
		token:  "tok",
		owner:  ControlAgent,
		send:   func([]byte) {},
		remote: &remoteSession{token: "rtok", ready: true, group: 123},
	}
	ts := &transferSession{
		session:  sBlock,
		remote:   sBlock.remote,
		fromCLI:  true,
		group:    123,
		cancelCh: make(chan struct{}),
	}
	sBlock.transfer = ts
	fakeRes := &TransferReservation{session: sBlock, state: ts}

	// 绕过 foregroundGroup 依赖的直接阻塞写入测试：替换 checkTransferBoundLocked 前置状态。
	// 直接用一个阻塞写协程验证 abortTransferWrite / TakeOver 唤醒 SetWriteDeadline。
	writeDone := make(chan error, 1)
	go func() {
		sBlock.mu.Lock()
		ts.writing = true
		sBlock.mu.Unlock()
		sBlock.writeMu.Lock()
		_, wErr := sBlock.pty.Write(fill)
		sBlock.mu.Lock()
		ts.writing = false
		if ts.resetWriteDeadline {
			_ = sBlock.pty.SetWriteDeadline(time.Time{})
			ts.resetWriteDeadline = false
		}
		sBlock.mu.Unlock()
		sBlock.writeMu.Unlock()
		writeDone <- wErr
	}()

	// 等待写入进入阻塞状态后触发 TakeOver。
	time.Sleep(30 * time.Millisecond)
	sBlock.TakeOver()

	select {
	case wErr := <-writeDone:
		if wErr == nil {
			t.Fatal("阻塞写入应被 TakeOver 打断")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("TakeOver 未能打断阻塞的协议写入")
	}
	if !fakeRes.TakenOver() || sBlock.ControlOwner() != ControlHumanTakeover {
		t.Fatalf("接管状态错误: takenOver=%v owner=%v", fakeRes.TakenOver(), sBlock.ControlOwner())
	}
	// 接管后再次尝试写入或发送取消序列必须被拒绝，不补发任何字节。
	if err := fakeRes.WriteTransfer(context.Background(), []byte("extra")); !errors.Is(err, ErrTransferTakenOver) {
		t.Fatalf("接管后写入应返回 ErrTransferTakenOver，实际: %v", err)
	}
	if err := fakeRes.WriteTransferCancel(context.Background()); !errors.Is(err, ErrTransferTakenOver) {
		t.Fatalf("接管后不应发送取消序列，实际: %v", err)
	}
}

func TestTransferDemuxSplitHandshakeFakeAndAdjacentPrompt(t *testing.T) {
	// 1. 拆分握手（单字节喂入）+ 协议字节不进终端屏幕 + 结束标记紧邻 E:0 和 P:1。
	t.Run("split handshake and adjacent prompt", func(t *testing.T) {
		s := &Session{
			token:  "localtok",
			marker: []byte("\x1eWT:localtok:"),
			remote: &remoteSession{
				token:  "remotetok",
				marker: []byte("\x1eWT:remotetok:"),
				ready:  false,
			},
			owner: ControlAgent,
		}
		req := &request{
			remote:         true,
			remoteBinding:  s.remote,
			started:        true,
			transferSilent: true,
			done:           make(chan struct{}),
		}
		outFile, err := os.CreateTemp(t.TempDir(), "cmd-out-")
		if err != nil {
			t.Fatal(err)
		}
		defer outFile.Close()
		req.output = outFile
		s.active = req
		ts := &transferSession{session: s, remote: s.remote, cancelCh: make(chan struct{})}
		s.transfer = ts
		d := newTransferDemux("nonce123", 1, s.remote, s.marker, s.remote.marker) // 期待 ZRINIT (1)
		ts.demux = d
		stream := &DemuxStream{demux: d}

		zrinit := buildHexHeader(1, [4]byte{0, 0, 0, 0x23})
		zfin := buildHexHeader(8, [4]byte{0, 0, 0, 0})
		secretPayload := []byte("SECRET_BINARY_FILE_BYTES_0123456789")

		var full bytes.Buffer
		full.WriteString("\x1eWT-ZM-BEGIN:nonce123\x1f")
		full.Write(zrinit)
		full.Write(secretPayload)
		full.Write(zfin)
		full.WriteString("\x1eWT-ZM-END:nonce123:0\x1f")
		full.WriteString("\x1eWT:remotetok:E:0\x1f")
		full.WriteString("\x1eWT:remotetok:C:7\x1f")
		full.WriteString("\x1eWT:remotetok:P:7\x1f")

		var gotStream bytes.Buffer
		readDone := make(chan error, 1)
		go func() {
			_, err := io.Copy(&gotStream, stream)
			readDone <- err
		}()

		// 前半部分逐字节喂入，验证跨多次读取的 beginMarker 和握手头。
		raw := full.Bytes()
		splitAt := len("\x1eWT-ZM-BEGIN:nonce123\x1f") + len(zrinit) + 5
		for i := 0; i < splitAt; i++ {
			s.feedOutput(raw[i : i+1])
		}
		// 剩余部分（含协议尾部 + WT-ZM-END + E:0 + P:7）一次喂入，验证紧邻恢复。
		s.feedOutput(raw[splitAt:])

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := stream.WaitHandshake(ctx); err != nil {
			t.Fatalf("拆分握手失败: %v", err)
		}
		if err := <-readDone; err != nil {
			t.Fatalf("读取分流数据失败: %v", err)
		}
		code, exited := stream.ToolExit()
		if !exited || code != 0 {
			t.Fatalf("工具退出态异常: exited=%v code=%d", exited, code)
		}
		wantStream := append(append([]byte(nil), zrinit...), secretPayload...)
		wantStream = append(wantStream, zfin...)
		if !bytes.Equal(gotStream.Bytes(), wantStream) {
			t.Fatalf("分流字节不匹配: got=%x want=%x", gotStream.Bytes(), wantStream)
		}
		// 协议内容绝不能进入终端画面 s.parsed 或普通命令输出！
		s.mu.Lock()
		parsed := string(s.parsed)
		ready := s.remote.ready
		s.mu.Unlock()
		if strings.Contains(parsed, "SECRET_BINARY") || strings.Contains(parsed, "\x18B") {
			t.Fatalf("协议字节泄漏到了终端画面: %q", parsed)
		}
		if !ready {
			t.Fatal("紧邻的 E:0 与 P:7 未恢复 remote.ready")
		}
		select {
		case <-req.done:
		case <-time.After(time.Second):
			t.Fatal("紧邻的提示符未完成底层命令")
		}
		captured, _ := os.ReadFile(outFile.Name())
		if strings.Contains(string(captured), "SECRET_BINARY") {
			t.Fatalf("协议字节泄漏到了命令输出: %q", string(captured))
		}
	})

	// 2. 伪握手（错误 CRC）必须被拒绝，且其后迟到的协议帧在 WT-ZM-END 前不得泄漏到终端画面。
	t.Run("fake handshake rejected and late frames absorbed", func(t *testing.T) {
		s := &Session{token: "t", marker: []byte("\x1eWT:t:")}
		d := newTransferDemux("nonce-fake", 1, nil, s.marker, nil)
		s.transfer = &transferSession{session: s, cancelCh: make(chan struct{}), demux: d}
		stream := &DemuxStream{demux: d}

		s.feedOutput([]byte("\x1eWT-ZM-BEGIN:nonce-fake\x1f**\x18B0100000000ffff\r\n"))
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := stream.WaitHandshake(ctx); err == nil {
			t.Fatal("错误 CRC 的伪握手应被拒绝")
		}
		// 中止后对端仍吐出迟到协议字节，随后发出 WT-ZM-END 和正常提示符文本。
		s.feedOutput([]byte("LATE_ZMODEM_SECRET_BYTES\x1eWT-ZM-END:nonce-fake:1\x1fAFTER_END_OK"))
		s.mu.Lock()
		parsed := string(s.parsed)
		s.mu.Unlock()
		if strings.Contains(parsed, "LATE_ZMODEM_SECRET_BYTES") || strings.Contains(parsed, "\x18B") {
			t.Fatalf("中止后的迟到协议帧泄漏到了终端画面: %q", parsed)
		}
		if !strings.Contains(parsed, "AFTER_END_OK") {
			t.Fatalf("WT-ZM-END 之后的正常终端输出应恢复: %q", parsed)
		}
	})

	// 2b. 未握手前和工具退出后，WriteTransfer 与 WriteTransferCancel 均不得向 PTY 写入任何字节。
	t.Run("protocol write refused before handshake and after exit", func(t *testing.T) {
		f := remoteFixture(t)
		attachFixture(t, f)
		waitRemoteReady(t, f)

		res, err := f.s.ReserveTransfer("req-proto-gate", true)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Release(true)

		// 未启用 demux（未握手）-> 拒绝写入与取消。
		if err := res.WriteTransfer(context.Background(), []byte("abc")); !errors.Is(err, ErrTransferNotInProtocol) {
			t.Fatalf("未握手时 WriteTransfer 应返回 ErrTransferNotInProtocol，实际: %v", err)
		}
		if err := res.WriteTransferCancel(context.Background()); !errors.Is(err, ErrTransferNotInProtocol) {
			t.Fatalf("未握手时 WriteTransferCancel 应返回 ErrTransferNotInProtocol，实际: %v", err)
		}

		// 启用 demux 但尚未收到合法握手 -> 仍拒绝。
		stream, err := res.StartDemux("nonce-gate", 1)
		if err != nil {
			t.Fatal(err)
		}
		if err := res.WriteTransfer(context.Background(), []byte("abc")); !errors.Is(err, ErrTransferNotInProtocol) {
			t.Fatalf("等待握手期间应拒绝 WriteTransfer: %v", err)
		}

		// 已取消的 ctx 调用 RunRemoteCommand 不得入队也不得发送（sent=false）。
		canceledCtx, cancelFn := context.WithCancel(context.Background())
		cancelFn()
		_, _, sent, rErr := res.RunRemoteCommand(canceledCtx, "echo should-not-run", true)
		if rErr == nil || sent {
			t.Fatalf("已取消的 ctx 不得入队或发送命令: sent=%v err=%v", sent, rErr)
		}
		stream.Close()
		res.StopDemux()
	})

	// 3. 工具提前退出（未发握手直接发 WT-ZM-END）应立即返回错误与退出码。
	t.Run("early tool exit before handshake", func(t *testing.T) {
		s := &Session{token: "t", marker: []byte("\x1eWT:t:")}
		d := newTransferDemux("nonce-early", 1, nil, s.marker, nil)
		s.transfer = &transferSession{session: s, cancelCh: make(chan struct{}), demux: d}
		stream := &DemuxStream{demux: d}

		s.feedOutput([]byte("\x1eWT-ZM-BEGIN:nonce-early\x1f\x1eWT-ZM-END:nonce-early:127\x1f"))
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := stream.WaitHandshake(ctx); err == nil || !strings.Contains(err.Error(), "127") {
			t.Fatalf("工具提前退出应报错并包含退出码: %v", err)
		}
		code, exited := stream.ToolExit()
		if !exited || code != 127 {
			t.Fatalf("退出码 = %d exited=%v，期望 127", code, exited)
		}
	})

	// 4. 握手超时应返回 DeadlineExceeded。
	t.Run("handshake timeout", func(t *testing.T) {
		d := newTransferDemux("nonce-to", 1, nil, nil, nil)
		stream := &DemuxStream{demux: d}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		if err := stream.WaitHandshake(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("握手超时错误 = %v，期望 DeadlineExceeded", err)
		}
	})

	// 5. 未经请求的握手输出：无活跃传输时，ZMODEM 字节只作为普通终端输出，不会触发分流。
	t.Run("unsolicited handshake ignored", func(t *testing.T) {
		s := &Session{token: "t", marker: []byte("\x1eWT:t:"), initSeen: true}
		zrq := buildHexHeader(0, [4]byte{})
		s.feedOutput(zrq)
		s.mu.Lock()
		got := append([]byte(nil), s.parsed...)
		s.mu.Unlock()
		if !bytes.Equal(got, zrq) {
			t.Fatalf("无传输请求时不应分流输出: got=%x want=%x", got, zrq)
		}
	})

	// 6. 有界缓冲背压与取消唤醒。
	t.Run("bounded backpressure unblocks on cancel", func(t *testing.T) {
		d := newTransferDemux("nonce-bp", 1, nil, nil, nil)
		d.state = demuxStreaming
		chunk := bytes.Repeat([]byte("Z"), demuxPipeLimit+1024)
		done := make(chan bool, 1)
		go func() {
			done <- d.writeConsumer(chunk)
		}()
		// 等待写满阻塞。
		select {
		case <-done:
			t.Fatal("缓冲满时应触发背压阻塞")
		case <-time.After(40 * time.Millisecond):
		}
		d.stop()
		select {
		case ok := <-done:
			if ok {
				t.Fatal("取消后写入应中止返回 false")
			}
		case <-time.After(time.Second):
			t.Fatal("取消未唤醒背压阻塞的写入")
		}
	})
}

func TestDualReservationStableOrderNoDeadlock(t *testing.T) {
	fA := remoteFixture(t)
	attachFixture(t, fA)
	waitRemoteReady(t, fA)

	fB := remoteFixture(t)
	attachFixture(t, fB)
	waitRemoteReady(t, fB)

	reservePair := func(reqID, id1 string, s1 *Session, id2 string, s2 *Session) (*TransferReservation, *TransferReservation, error) {
		if id1 == id2 {
			return nil, nil, errors.New("相同会话 ID")
		}
		first, second := s1, s2
		swapped := false
		if id1 > id2 {
			first, second = s2, s1
			swapped = true
		}
		r1, err := first.ReserveTransfer(reqID, true)
		if err != nil {
			return nil, nil, err
		}
		r2, err := second.ReserveTransfer(reqID, true)
		if err != nil {
			r1.Release(false)
			return nil, nil, err
		}
		if swapped {
			return r2, r1, nil
		}
		return r1, r2, nil
	}

	// 20 轮并发反向申请（A->B 与 B->A），每次必须至少一侧成功、绝不死锁、冲突侧零残留。
	for i := range 20 {
		var wg sync.WaitGroup
		results := make(chan error, 2)
		var r1a, r1b, r2a, r2b *TransferReservation
		wg.Add(2)
		go func() {
			defer wg.Done()
			var err error
			r1a, r1b, err = reservePair(fmt.Sprintf("ab-%d", i), "session_01", fA.s, "session_02", fB.s)
			if err == nil {
				time.Sleep(2 * time.Millisecond)
				r1a.Release(false)
				r1b.Release(false)
			}
			results <- err
		}()
		go func() {
			defer wg.Done()
			var err error
			r2a, r2b, err = reservePair(fmt.Sprintf("ba-%d", i), "session_02", fB.s, "session_01", fA.s)
			if err == nil {
				time.Sleep(2 * time.Millisecond)
				r2a.Release(false)
				r2b.Release(false)
			}
			results <- err
		}()
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatalf("第 %d 轮反向并发预留疑似死锁", i)
		}
		<-results
		<-results
		// 每轮结束两会话都不能有残留预留。
		checkA, err := fA.s.ReserveTransfer("probe-a", true)
		if err != nil {
			t.Fatalf("第 %d 轮后 session_01 存在残留预留: %v", i, err)
		}
		checkA.Release(false)
		checkB, err := fB.s.ReserveTransfer("probe-b", true)
		if err != nil {
			t.Fatalf("第 %d 轮后 session_02 存在残留预留: %v", i, err)
		}
		checkB.Release(false)
	}
}

func TestTransferDemuxPassiveDrainingAcrossTakeOverStopAndRelease(t *testing.T) {
	for _, mode := range []string{"takeover", "cancel_stop_release", "sigkill_marker_recovery"} {
		t.Run(mode, func(t *testing.T) {
			rPipe, wPipe, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer rPipe.Close()
			wFile, err := pollableMaster(wPipe)
			if err != nil {
				_ = wPipe.Close()
				t.Fatal(err)
			}
			defer wFile.Close()

			outFile, err := os.CreateTemp(t.TempDir(), "cmd-out-")
			if err != nil {
				t.Fatal(err)
			}
			defer outFile.Close()

			s := &Session{
				pty:      wFile,
				token:    "localtok",
				marker:   []byte("\x1eWT:localtok:"),
				initSeen: true,
				owner:    ControlAgent,
				send:     func([]byte) {},
				remote: &remoteSession{
					token:  "remotetok",
					marker: []byte("\x1eWT:remotetok:"),
					ready:  false,
				},
			}
			req := &request{
				remote:         true,
				remoteBinding:  s.remote,
				started:        true,
				transferSilent: true,
				output:         outFile,
				done:           make(chan struct{}),
			}
			s.active = req
			ts := &transferSession{session: s, remote: s.remote, fromCLI: true, cancelCh: make(chan struct{})}
			s.transfer = ts
			res := &TransferReservation{session: s, state: ts}
			d := newTransferDemux("nonce-drain", 1, s.remote, s.marker, s.remote.marker)
			ts.demux = d

			// 1. 完成合法握手进入流式阶段。
			zrinit := buildHexHeader(1, [4]byte{0, 0, 0, 0x23})
			s.feedOutput(append([]byte("\x1eWT-ZM-BEGIN:nonce-drain\x1f"), zrinit...))
			if !d.inProtocol() {
				t.Fatal("握手后应进入协议阶段")
			}

			// 2. 触发接管或取消 + StopDemux + Release。
			switch mode {
			case "takeover":
				s.TakeOver()
				// 接管不得发送任何取消字节，且立即交出人工控制权。
				if err := res.WriteTransferCancel(context.Background()); !errors.Is(err, ErrTransferTakenOver) {
					t.Fatalf("接管后不应发送取消字节: %v", err)
				}
				res.Release(true)
			case "cancel_stop_release", "sigkill_marker_recovery":
				res.StopDemux()
				res.Release(true)
			}

			// 确认管道中未写入任何取消序列字节。
			_ = wFile.Close()
			written, _ := io.ReadAll(rPipe)
			if len(written) != 0 {
				t.Fatalf("模式 %s 不应自动写入取消字节，实际写入 %x", mode, written)
			}

			// 3. 在 TakeOver / StopDemux / Release 之后，对端仍发送迟到的 ZMODEM 原始文件字节！
			s.feedOutput([]byte("LATE_BINARY_FILE_CHUNK_1_SECRET"))
			s.feedOutput([]byte("LATE_BINARY_FILE_CHUNK_2_SECRET"))

			// 4. 随后对端结束：真实 Bash PS1 顺序为 E -> C:9 -> PROMPT_ONCE>  -> P:9。
			if mode == "sigkill_marker_recovery" {
				s.feedOutput([]byte("\x1eWT:remotetok:E:137\x1f\x1eWT:remotetok:C:9\x1fPROMPT_ONCE> \x1eWT:remotetok:P:9\x1f"))
			} else {
				s.feedOutput([]byte("\x1eWT-ZM-END:nonce-drain:1\x1f\x1eWT:remotetok:E:1\x1f\x1eWT:remotetok:C:9\x1fPROMPT_ONCE> \x1eWT:remotetok:P:9\x1f"))
			}

			s.mu.Lock()
			parsed := string(s.parsed)
			draining := s.drainingDemux
			ready := s.remote.ready
			s.mu.Unlock()
			if strings.Contains(parsed, "LATE_BINARY_FILE_CHUNK") || strings.Contains(parsed, "\x18B") {
				t.Fatalf("迟到协议帧泄漏到了终端画面: %q", parsed)
			}
			if strings.Count(parsed, "PROMPT_ONCE> ") != 1 {
				t.Fatalf("尾随提示符应恰好交回一次: %q", parsed)
			}
			if draining != nil {
				t.Fatal("收到结束/恢复标记后应清除被动吸收器")
			}
			if !ready {
				t.Fatal("收到尾随 P:9 后应恢复远端提示符就绪")
			}
			captured, _ := os.ReadFile(outFile.Name())
			if strings.Contains(string(captured), "LATE_BINARY_FILE_CHUNK") {
				t.Fatalf("迟到协议帧泄漏到了命令输出捕获: %q", string(captured))
			}
		})
	}
}

func TestTransferDemuxActiveRecoveryMarkersAcrossFragments(t *testing.T) {
	// 验证主动等待握手（demuxWaitHandshake）与主动传输（demuxStreaming）期间，
	// 当 SSH 突然断开而出现带本次令牌的本地外层 Shell 标记（或远端恢复标记）且按分片到达时：
	// 1. 立即结束分流并禁止继续向已回到本地提示符的会话写入任何协议/取消数据；
	// 2. 触发 remoteDisconnected（s.remote == nil）；
	// 3. 保留标记后的普通输出且只解析一次、不泄漏之前的协议字节。
	for _, stage := range []string{"wait_handshake_local_disconnect", "streaming_local_disconnect", "streaming_remote_prompt_recovery"} {
		t.Run(stage, func(t *testing.T) {
			rPipe, wPipe, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer rPipe.Close()
			wFile, err := pollableMaster(wPipe)
			if err != nil {
				_ = wPipe.Close()
				t.Fatal(err)
			}
			defer wFile.Close()

			s := &Session{
				pty:      wFile,
				token:    "localtok",
				marker:   []byte("\x1eWT:localtok:"),
				initSeen: true,
				owner:    ControlAgent,
				send:     func([]byte) {},
				remote: &remoteSession{
					token:  "remotetok",
					marker: []byte("\x1eWT:remotetok:"),
					ready:  false,
					group:  999,
				},
			}
			ts := &transferSession{session: s, remote: s.remote, fromCLI: true, group: 999, cancelCh: make(chan struct{})}
			s.transfer = ts
			res := &TransferReservation{session: s, state: ts}

			d := newTransferDemux("nactive", 1, s.remote, s.marker, s.remote.marker)
			ts.demux = d
			stream := &DemuxStream{demux: d}

			// 先进入 WT-ZM-BEGIN，按场景决定是否完成合法 ZRINIT 握手进入 demuxStreaming。
			s.feedOutput([]byte("\x1eWT-ZM-BEGIN:nactive\x1f"))
			if stage != "wait_handshake_local_disconnect" {
				s.feedOutput(buildHexHeader(1, [4]byte{}))
				readBuf := make([]byte, 128)
				n, rErr := stream.Read(readBuf)
				if rErr != nil || n == 0 {
					t.Fatalf("应先读取到合法握手帧: n=%d err=%v", n, rErr)
				}
				if !d.inProtocol() {
					t.Fatal("握手后应处于 inProtocol")
				}
				// 再送一段协议字节，绝不能泄漏到屏幕。
				s.feedOutput([]byte("BINARY_ZDATA_SECRET_BYTES"))
			}

			// 构造被拆成多片到达的可信恢复标记 + 尾随普通输出。
			var recoverySeq []byte
			if stage == "streaming_remote_prompt_recovery" {
				recoverySeq = []byte("\x1eWT:remotetok:P:7\x1fREMOTE_PROMPT_ONCE> ")
			} else {
				recoverySeq = []byte("\x1eWT:localtok:P\x1fLOCAL_ZSH_PROMPT_ONCE% ")
			}
			// 刻意将恢复标记拆成 4 片（覆盖跨片 partialSuffixMatch 边界）。
			s.feedOutput(recoverySeq[:4])
			s.feedOutput(recoverySeq[4:10])
			s.feedOutput(recoverySeq[10:15])
			s.feedOutput(recoverySeq[15:])

			if d.inProtocol() {
				t.Fatal("检测到可信恢复标记后必须立即退出 inProtocol 禁止写入")
			}
			if wErr := res.WriteTransfer(context.Background(), []byte("MUST_NOT_WRITE")); wErr == nil {
				t.Fatal("恢复标记到达后 WriteTransfer 必须拒绝写入")
			}
			if cErr := res.WriteTransferCancel(context.Background()); cErr == nil {
				t.Fatal("恢复标记到达后 WriteTransferCancel 必须拒绝向提示符发送取消字节")
			}
			// 验证读取端立即收到错误退出（不阻塞等待超时）。
			readDone := make(chan error, 1)
			go func() {
				buf := make([]byte, 64)
				for {
					_, rErr := stream.Read(buf)
					if rErr != nil {
						readDone <- rErr
						return
					}
				}
			}()
			select {
			case rErr := <-readDone:
				if rErr == nil || errors.Is(rErr, io.EOF) {
					t.Fatalf("异常恢复标记中断应返回中止错误而非正常 EOF: %v", rErr)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("主动阶段检测到恢复标记后消费端未立即唤醒退出")
			}

			s.mu.Lock()
			parsed := string(s.parsed)
			rem := s.remote
			draining := s.drainingDemux
			s.mu.Unlock()
			if strings.Contains(parsed, "BINARY_ZDATA_SECRET_BYTES") || strings.Contains(parsed, "\x18B") {
				t.Fatalf("协议字节泄漏到了终端画面: %q", parsed)
			}
			if draining != nil {
				t.Fatal("收到可信恢复标记后不应残余 drainingDemux")
			}
			if stage == "streaming_remote_prompt_recovery" {
				if strings.Count(parsed, "REMOTE_PROMPT_ONCE> ") != 1 {
					t.Fatalf("远端尾随提示符应恰好交回一次: %q", parsed)
				}
			} else {
				if rem != nil {
					t.Fatal("外层本地 Shell 恢复标记到达后必须立即触发 remoteDisconnected (s.remote == nil)")
				}
				if strings.Count(parsed, "LOCAL_ZSH_PROMPT_ONCE% ") != 1 {
					t.Fatalf("本地外层提示符应恰好交回一次: %q", parsed)
				}
			}

			_ = wFile.Close()
			written, _ := io.ReadAll(rPipe)
			if len(written) != 0 {
				t.Fatalf("检测到恢复标记后绝不能向 PTY 写入任何字节，实际写入: %q", string(written))
			}
		})
	}
}

func TestTransferWriteAgentPTYRechecksUnderWriteMu(t *testing.T) {
	for _, cancelBy := range []string{"context_cancel", "takeover"} {
		t.Run(cancelBy, func(t *testing.T) {
			rPipe, wPipe, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer rPipe.Close()
			wFile, err := pollableMaster(wPipe)
			if err != nil {
				_ = wPipe.Close()
				t.Fatal(err)
			}
			defer wFile.Close()

			s := &Session{
				pty:   wFile,
				token: "tok",
				owner: ControlAgent,
				send:  func([]byte) {},
				remote: &remoteSession{
					token: "rtok",
					ready: true,
					group: 999,
				},
			}
			ts := &transferSession{session: s, remote: s.remote, fromCLI: true, group: 999, cancelCh: make(chan struct{})}
			s.transfer = ts

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			req := &request{
				transfer:      ts,
				transferCtx:   ctx,
				remote:        true,
				remoteBinding: s.remote,
			}

			// 先占住 s.writeMu 模拟排队等待写锁。
			s.writeMu.Lock()
			done := make(chan struct {
				n    int
				sent bool
				err  error
			}, 1)
			go func() {
				s.mu.Lock()
				n, wErr := s.writeAgentPTY(req, []byte("PUBLISH_CMD_MUST_NOT_WRITE\r"))
				sent := req.sent
				s.mu.Unlock()
				done <- struct {
					n    int
					sent bool
					err  error
				}{n: n, sent: sent, err: wErr}
			}()

			// 等协程阻塞在 writeMu 上再触发取消或接管。
			time.Sleep(25 * time.Millisecond)
			if cancelBy == "context_cancel" {
				cancel()
			} else {
				s.TakeOver()
			}
			s.writeMu.Unlock()

			got := <-done
			if got.err == nil || got.sent || got.n != 0 {
				t.Fatalf("%s 下持写锁复核应拒绝写入并报 sent=false: got=%+v", cancelBy, got)
			}
			_ = wFile.Close()
			written, _ := io.ReadAll(rPipe)
			if len(written) != 0 {
				t.Fatalf("%s 下绝不能有字节写入 PTY，实际写入: %q", cancelBy, string(written))
			}
		})
	}

	// 验证传输命令在已经进入 s.pty.Write（r.injecting=true、r.writeStarted=true）但尚未返回并写 r.sent=true 时被取消，
	// RunRemoteCommand 必须返回 sent=true（供发布层判定为 publish_unknown，而非误报 not_published）。
	t.Run("cancel mid pty.Write reports sent true as unknown rather than not_published", func(t *testing.T) {
		sleepCmd := exec.Command("/bin/sh", "-c", "stty raw -echo; printf READY; exec /bin/sleep 30")
		master, err := pty.Start(sleepCmd)
		if err != nil {
			t.Fatalf("启动隔离 PTY 进程失败: %v", err)
		}
		t.Cleanup(func() {
			if sleepCmd.Process != nil {
				_ = syscall.Kill(-sleepCmd.Process.Pid, syscall.SIGKILL)
				_ = sleepCmd.Process.Kill()
			}
			_ = sleepCmd.Wait()
		})
		wFile, err := pollableMaster(master)
		if err != nil {
			_ = master.Close()
			t.Fatal(err)
		}
		defer wFile.Close()

		// 等子进程切到 raw -echo 模式后再填充 PTY 缓冲，避免规范模式丢弃溢出输入。
		_ = wFile.SetReadDeadline(time.Now().Add(3 * time.Second))
		readyBuf := make([]byte, 32)
		nReady, rErr := wFile.Read(readyBuf)
		_ = wFile.SetReadDeadline(time.Time{})
		if rErr != nil || !bytes.Contains(readyBuf[:nReady], []byte("READY")) {
			t.Fatalf("等待隔离 PTY raw 模式就绪失败: n=%d buf=%q err=%v", nReady, string(readyBuf[:nReady]), rErr)
		}

		// 把 raw PTY 写入缓冲填满（sleep 不读 stdin），确保后续 s.pty.Write(largeCmd) 真正阻塞在内核写操作中。
		fill := bytes.Repeat([]byte("X"), 4096)
		filled := false
		for range 128 {
			_ = wFile.SetWriteDeadline(time.Now().Add(25 * time.Millisecond))
			_, fErr := wFile.Write(fill)
			if fErr != nil {
				filled = true
				break
			}
		}
		_ = wFile.SetWriteDeadline(time.Time{})
		if !filled {
			t.Fatal("未能填满 raw PTY 写缓冲以构造阻塞写窗口")
		}

		sendCh := make(chan []byte, 8)
		stopSend := make(chan struct{})
		s := &Session{
			pty:   wFile,
			dir:   t.TempDir(),
			token: "tok",
			owner: ControlAgent,
		}
		grp, err := s.foregroundGroup()
		if err != nil || grp <= 1 {
			t.Fatalf("获取真实 PTY 前台进程组失败: grp=%d err=%v", grp, err)
		}
		s.remote = &remoteSession{
			token: "rtok",
			ready: true,
			group: grp,
		}
		s.send = func(p []byte) {
			cp := append([]byte(nil), p...)
			select {
			case sendCh <- cp:
			case <-stopSend:
			}
		}
		writerDone := make(chan struct{})
		go func() {
			defer close(writerDone)
			for {
				select {
				case p := <-sendCh:
					_, _ = s.Write(p)
				case <-stopSend:
					return
				}
			}
		}()
		defer func() {
			close(stopSend)
			_ = wFile.Close()
			<-writerDone
		}()

		ts := &transferSession{session: s, remote: s.remote, fromCLI: true, group: grp, cancelCh: make(chan struct{})}
		s.transfer = ts
		res := &TransferReservation{session: s, state: ts}

		cmdCtx, cmdCancel := context.WithCancel(context.Background())
		defer cmdCancel()
		cmdDone := make(chan struct {
			sent bool
			err  error
		}, 1)
		largeCmd := "echo " + strings.Repeat("P", 64*1024)
		go func() {
			_, _, sent, rErr := res.RunRemoteCommand(cmdCtx, largeCmd, true)
			cmdDone <- struct {
				sent bool
				err  error
			}{sent: sent, err: rErr}
		}()

		// 精确观察到命令真正进入 s.pty.Write（injecting=true 且 writeStarted=true）后再取消 ctx。
		deadline := time.Now().Add(3 * time.Second)
		enteredWrite := false
		for time.Now().Before(deadline) {
			s.mu.Lock()
			if s.active != nil && s.active.injecting && s.active.writeStarted {
				enteredWrite = true
			}
			s.mu.Unlock()
			if enteredWrite {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if !enteredWrite {
			t.Fatal("测试未能观察到命令进入 s.pty.Write（injecting && writeStarted）")
		}
		cmdCancel()

		select {
		case got := <-cmdDone:
			if got.err == nil {
				t.Fatal("写入期间取消应返回错误")
			}
			if !got.sent {
				t.Fatal("写入已进入 s.pty.Write 时取消绝不能返回 sent=false（否则会误判为 not_published）")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("取消后 RunRemoteCommand 未在有界时间内返回")
		}
	})
}

func TestPromptTransferBootstrapInteractiveAndGuards(t *testing.T) {
	// 1. 验证未启用 GUI 提示符回调时，bootstrap 不注入 rz/sz 函数；启用后支持长 base64 Z: 分片标记。
	t.Run("long fragmented Z marker parsed intact and gated on prompt ready", func(t *testing.T) {
		gotCh := make(chan PromptTransferRequest, 2)
		s := &Session{
			token:    "localtok",
			marker:   []byte("\x1eWT:localtok:"),
			initSeen: true,
			owner:    ControlHuman,
			remote: &remoteSession{
				token:   "remotetok",
				marker:  []byte("\x1eWT:remotetok:"),
				ready:   false,
				pending: 1,
			},
			onPromptTransfer: func(req PromptTransferRequest) {
				gotCh <- req
			},
		}
		longCWD := "/var/folders/very/long/path/with spaces/中文目录/sub01/sub02"
		longArg := "目录/带空格的文件名 a b c d e f g.txt"
		marker := fmt.Sprintf("\x1eWT:remotetok:Z:sz:%s:%s\x1f",
			encodeTestBase64(longCWD), encodeTestBase64(longArg))
		// 故意按 17 字节分片送入（远超 64 字节旧限制），验证不会被截断丢弃。
		for i := 0; i < len(marker); i += 17 {
			end := min(i+17, len(marker))
			s.feedOutput([]byte(marker[i:end]))
		}
		// 此时尚未收到 P:1，绝不能提前触发回调。
		select {
		case req := <-gotCh:
			t.Fatalf("提示符尚未就绪前不应触发提示符传输: %+v", req)
		case <-time.After(30 * time.Millisecond):
		}
		// 送入 C:1 与 P:1，等待提示符就绪后应立即触发一次。
		s.feedOutput([]byte("\x1eWT:remotetok:C:1\x1f\x1eWT:remotetok:P:1\x1f"))
		select {
		case req := <-gotCh:
			if req.Direction != "download" || req.RemoteToken != "remotetok" || req.RemoteCWD != longCWD || req.RemoteArg != longArg {
				t.Fatalf("提示符传输参数解析错误: %+v", req)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("提示符就绪后未触发提示符传输回调")
		}

		// 错误 token 或空闲态（pending=0）的伪造 Z: 标记与裸握手均不得触发。
		s.feedOutput([]byte("\x1eWT:wrongtok:Z:rz::\x1f**\x18B0100000067b610\r\x8a\x11"))
		s.feedOutput([]byte("\x1eWT:remotetok:Z:rz::\x1f\x1eWT:remotetok:C:2\x1f\x1eWT:remotetok:P:2\x1f"))
		select {
		case req := <-gotCh:
			t.Fatalf("伪造 token、裸握手或无用户提交态不得触发回调: %+v", req)
		case <-time.After(40 * time.Millisecond):
		}
	})

	// 2. 在真实隔离嵌套交互式 Bash 中验证：不覆盖已有 alias/函数、rz/sz/'带空格'/裸 sz 触发与非交互/子 Shell/CLI 绕过。
	t.Run("real attached bash rz sz quoted paths user alias preservation and non-interactive bypass", func(t *testing.T) {
		t.Setenv("SHELL", "/bin/zsh")
		s, err := New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		gotCh := make(chan PromptTransferRequest, 8)
		s.SetPromptTransferHandler(func(req PromptTransferRequest) {
			gotCh <- req
		})

		sendCh := make(chan []byte, 64)
		stopSend := make(chan struct{})
		readDone := make(chan struct{})
		var screenMu sync.Mutex
		var screen bytes.Buffer
		s.SetSender(func(p []byte) {
			cp := append([]byte(nil), p...)
			select {
			case sendCh <- cp:
			case <-stopSend:
			}
		})
		go func() {
			for {
				select {
				case p := <-sendCh:
					_, _ = s.Write(p)
				case <-stopSend:
					return
				}
			}
		}()
		go func() {
			defer close(readDone)
			buf := make([]byte, 4096)
			for {
				n, rErr := s.Read(buf)
				if n > 0 {
					screenMu.Lock()
					screen.Write(buf[:n])
					screenMu.Unlock()
				}
				if rErr != nil {
					return
				}
			}
		}()
		t.Cleanup(func() {
			_ = s.Close()
			close(stopSend)
			select {
			case <-readDone:
			case <-time.After(3 * time.Second):
			}
		})

		// 等待外层 zsh 就绪。
		readyDeadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(readyDeadline) {
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			res := s.Execute(ctx, "true")
			cancel()
			if res.Output != nil {
				_ = res.Output.Close()
				_ = os.Remove(res.Output.Name())
			}
			if res.Err == nil && res.ExitCode == 0 {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		_ = s.ReleaseControl()

		// 启动带已有 alias/函数测试与干净工作目录的隔离交互式 Bash。
		workDir := t.TempDir()
		launcher := filepath.Join(workDir, "inner.sh")
		scriptBody := fmt.Sprintf("#!/bin/sh\ncd '%s'\nexport PS1='WT_PT> '\nprintf 'WT_PT_BOOT\\n'\nexec /bin/bash --noprofile --norc -i\n", workDir)
		if err := os.WriteFile(launcher, []byte(scriptBody), 0700); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Write([]byte(launcher + "\r")); err != nil {
			t.Fatal(err)
		}
		waitScreen := func(substr string) {
			t.Helper()
			dl := time.Now().Add(5 * time.Second)
			for time.Now().Before(dl) {
				screenMu.Lock()
				ok := strings.Contains(screen.String(), substr)
				screenMu.Unlock()
				if ok {
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
			screenMu.Lock()
			cur := screen.String()
			screenMu.Unlock()
			t.Fatalf("等待屏幕出现 %q 超时；当前输出: %q", substr, cur)
		}
		waitScreen("WT_PT_BOOT")
		waitScreen("WT_PT> ")

		// 先测试用户已有 alias rz 与函数 sz() 时，attach 正常成功且不覆盖用户定义。
		if _, err := s.Write([]byte("alias rz='echo USER_ALIAS_RZ'; sz(){ echo USER_FN_SZ; }\r")); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)

		attachWithTimeout := func(label string) {
			t.Helper()
			aCtx, aCancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer aCancel()
			attachScriptCh := make(chan string, 1)
			attachErrCh := make(chan error, 1)
			go func() {
				attachErrCh <- s.Attach(aCtx, "bash", func(sc string) error {
					attachScriptCh <- sc
					return nil
				})
			}()
			select {
			case sc := <-attachScriptCh:
				if _, err := s.Write([]byte(sc + "\r")); err != nil {
					t.Fatalf("%s 写入接入脚本失败: %v", label, err)
				}
			case err := <-attachErrCh:
				t.Fatalf("%s 提前失败: %v", label, err)
			case <-time.After(10 * time.Second):
				t.Fatalf("%s 等待接入脚本超时", label)
			}
			select {
			case err := <-attachErrCh:
				if err != nil {
					t.Fatalf("%s 失败: %v", label, err)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("%s 等待接入完成超时", label)
			}
		}

		attachWithTimeout("首次接入(含已有 alias/函数)")

		// 验证已有 alias rz 与函数 sz() 保持原样且不触发提示符传输。
		if _, err := s.Write([]byte("rz\r")); err != nil {
			t.Fatal(err)
		}
		waitScreen("USER_ALIAS_RZ")
		if _, err := s.Write([]byte("sz\r")); err != nil {
			t.Fatal(err)
		}
		waitScreen("USER_FN_SZ")
		select {
		case req := <-gotCh:
			t.Fatalf("用户已有 alias/函数时不应覆盖或触发提示符传输: %+v", req)
		case <-time.After(80 * time.Millisecond):
		}

		// 退出第一个内层 Bash，再起一个干净的隔离 Bash 重新接入，验证 rz、sz '目录/a b.txt'、裸 sz 及非交互绕过。
		if _, err := s.Write([]byte("exit\r")); err != nil {
			t.Fatal(err)
		}
		waitDetach := time.Now().Add(5 * time.Second)
		for time.Now().Before(waitDetach) {
			if s.SessionDiagnostic().Remote == "none" {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if s.SessionDiagnostic().Remote != "none" {
			t.Fatalf("退出内层 Bash 后未回到 remote=none: %+v", s.SessionDiagnostic())
		}
		launcher2 := filepath.Join(workDir, "inner2.sh")
		scriptBody2 := fmt.Sprintf("#!/bin/sh\ncd '%s'\nexport PS1='WT_PT2> '\nprintf 'WT_PT2_BOOT\\n'\nexec /bin/bash --noprofile --norc -i\n", workDir)
		if err := os.WriteFile(launcher2, []byte(scriptBody2), 0700); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Write([]byte(launcher2 + "\r")); err != nil {
			t.Fatal(err)
		}
		waitScreen("WT_PT2_BOOT")
		waitScreen("WT_PT2> ")

		attachWithTimeout("二次接入(干净交互式 Bash)")

		// 2a. 输入 rz -> 触发 upload，不产生裸握手，且立即能续输下一条命令。
		if _, err := s.Write([]byte("rz\r")); err != nil {
			t.Fatal(err)
		}
		select {
		case req := <-gotCh:
			if req.Direction != "upload" || req.RemoteArg != "" || !strings.HasSuffix(req.RemoteCWD, filepath.Base(workDir)) {
				t.Fatalf("rz 触发参数异常: %+v", req)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("输入 rz 后未收到提示符传输事件")
		}

		// 2b. 输入 sz '目录/a b.txt' -> 触发 download 并保留带空格路径。
		if _, err := s.Write([]byte("sz '目录/a b.txt'\r")); err != nil {
			t.Fatal(err)
		}
		select {
		case req := <-gotCh:
			if req.Direction != "download" || req.RemoteArg != "目录/a b.txt" {
				t.Fatalf("sz 带空格路径解析错误: %+v", req)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("输入 sz '目录/a b.txt' 后未收到提示符传输事件")
		}

		// 2c. 输入裸 sz -> 触发 download 且 RemoteArg 为空。
		if _, err := s.Write([]byte("sz\r")); err != nil {
			t.Fatal(err)
		}
		select {
		case req := <-gotCh:
			if req.Direction != "download" || req.RemoteArg != "" {
				t.Fatalf("裸 sz 解析错误: %+v", req)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("输入裸 sz 后未收到提示符传输事件")
		}

		// 2d. 取消后原 Bash 仍可正常执行普通命令，且 CLI/子 Shell 调用不触发提示符传输。
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		res := s.Execute(ctx, "printf 'CONT_OK'; (sz --version >/dev/null 2>&1 || true)")
		cancel()
		if res.Output != nil {
			out, _ := io.ReadAll(res.Output)
			_ = res.Output.Close()
			_ = os.Remove(res.Output.Name())
			if res.Err != nil || !strings.Contains(string(out), "CONT_OK") {
				t.Fatalf("提示符传输后执行普通命令失败: out=%q err=%v", string(out), res.Err)
			}
		} else if res.Err != nil {
			t.Fatalf("执行普通命令失败: %v", res.Err)
		}
		select {
		case req := <-gotCh:
			t.Fatalf("CLI/子 Shell 调用不应触发提示符传输: %+v", req)
		case <-time.After(80 * time.Millisecond):
		}
	})
}

func encodeTestBase64(s string) string {
	return base64.StdEncoding.EncodeToString([]byte(s))
}
