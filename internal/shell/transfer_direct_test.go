package shell

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDirectHandshakeSniffingAndIntentGuards(t *testing.T) {
	// 1. 验证未接入窗格下：人工提交 rz / sz 后识别分片和重发的有效握手，仅触发一次、不泄漏协议字节；
	// 坏 CRC、错误方向、未提交的孤立握手、Agent 命令以及已接入会话均不得触发。
	t.Run("intent armed handshake split resend and strict rejections", func(t *testing.T) {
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

		offers := make(chan DirectTransferOffer, 4)
		s := &Session{
			pty:      wFile,
			token:    "loctok",
			marker:   []byte("\x1eWT:loctok:"),
			initSeen: true,
			owner:    ControlHuman,
			send:     func([]byte) {},
		}
		s.SetDirectTransferHandler(func(o DirectTransferOffer) {
			offers <- o
		})

		// 1a. 未提交 rz/sz 时打印有效 ZRINIT/ZRQINIT：不得触发弹窗，普通文本原样进入屏幕。
		zrinit := buildHexHeader(1, [4]byte{})
		zrqinit := buildHexHeader(0, [4]byte{})
		s.feedOutput(append([]byte("UNSOLICITED_BEFORE"), zrinit...))
		s.feedOutput(append([]byte("UNSOLICITED_AFTER"), zrqinit...))
		select {
		case o := <-offers:
			t.Fatalf("未人工提交 rz/sz 时绝不能因远端输出握手而弹窗: %+v", o)
		case <-time.After(30 * time.Millisecond):
		}
		s.mu.Lock()
		gotParsed := string(s.parsed)
		s.parsed = nil
		s.mu.Unlock()
		if !strings.Contains(gotParsed, "UNSOLICITED_BEFORE") || !strings.Contains(gotParsed, "UNSOLICITED_AFTER") {
			t.Fatalf("未触发时普通输出应原样显示: %q", gotParsed)
		}

		// 1b. 用户提交无关命令（如 echo hi），即使随后输出有效 ZRINIT 也不得触发。
		if _, err := s.Write([]byte("echo hi\r")); err != nil {
			t.Fatal(err)
		}
		s.feedOutput(zrinit)
		select {
		case o := <-offers:
			t.Fatalf("无关命令后的握手不应触发弹窗: %+v", o)
		case <-time.After(30 * time.Millisecond):
		}
		s.mu.Lock()
		s.parsed = nil
		s.mu.Unlock()

		// 1c. 用户提交 rz 后：坏 CRC、方向相反的 ZRQINIT 不触发；随后合法 ZRINIT 分 3 片到达，再重发一次 ZRINIT -> 仅触发一次弹窗，协议字节不进画面。
		if _, err := s.Write([]byte("rz\r")); err != nil {
			t.Fatal(err)
		}
		badCRC := []byte("**\x18B0100000000ffff\r\n\x11")
		s.feedOutput(badCRC)
		s.feedOutput(zrqinit) // 方向不符（rz 期望 ZRINIT=1，不接受 ZRQINIT=0）
		select {
		case o := <-offers:
			t.Fatalf("坏 CRC 或方向不符的帧不得触发弹窗: %+v", o)
		case <-time.After(30 * time.Millisecond):
		}
		s.mu.Lock()
		s.parsed = nil
		s.mu.Unlock()

		// 合法 ZRINIT 前带普通文本且拆成 3 片到达，再重发 2 次 ZRINIT。
		s.feedOutput(append([]byte("rz waiting."), zrinit[:5]...))
		s.feedOutput(zrinit[5:15])
		s.feedOutput(zrinit[15:])
		s.feedOutput(zrinit)
		s.feedOutput(zrinit)

		var offer DirectTransferOffer
		select {
		case offer = <-offers:
			if offer.Direction != "upload" || offer.Token == "" {
				t.Fatalf("免接入上传握手事件异常: %+v", offer)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("分片合法 ZRINIT 未触发免接入上传事件")
		}
		select {
		case extra := <-offers:
			t.Fatalf("重发 ZRINIT 绝不能重复弹窗: %+v", extra)
		case <-time.After(40 * time.Millisecond):
		}

		// 验证：未抢占 Agent 控制权、未标记为已接入、协议握手未进屏幕、阻塞并发按键和命令。
		s.mu.Lock()
		screenDuring := string(s.parsed)
		ownerDuring := s.owner
		remoteDuring := s.remote
		s.mu.Unlock()
		if !strings.Contains(screenDuring, "rz waiting.") {
			t.Fatalf("握手前普通输出应保留: %q", screenDuring)
		}
		if strings.Contains(screenDuring, "\x18B01") {
			t.Fatalf("有效握手字节泄漏到了终端显示: %q", screenDuring)
		}
		if ownerDuring == ControlAgent || remoteDuring != nil {
			t.Fatalf("免接入不得获取 Agent 控制权或标记已接入: owner=%v remote=%v", ownerDuring, remoteDuring)
		}
		if _, err := s.StartCommand("echo busy", nil, false); err == nil {
			t.Fatal("免接入占用期间应拒绝并发 CLI 命令")
		}

		// 取消选择后发送一次取消序列，随后迟到的 BeginDirectTransfer 必须被拒绝。
		s.CancelDirectOffer(offer.Token)
		if _, err := s.BeginDirectTransfer(offer.Token); err == nil {
			t.Fatal("取消后的迟到选择必须被拒绝")
		}
		// 模拟远端取消退出后吐出 CAN 回显与新提示符。
		s.feedOutput([]byte("\x18\x18\x18\x18\x18\x08\x08\x08\x08\x08$ "))
		s.mu.Lock()
		afterCancel := string(s.parsed)
		s.mu.Unlock()
		if !strings.Contains(afterCancel, "$ ") || strings.Count(afterCancel, "$ ") != 1 {
			t.Fatalf("取消后尾随提示符应恰好显示一次: %q", afterCancel)
		}
	})

	// 2. 在未接入的真实隔离 Bash 中手输 rz 与 sz 文件，验证真实 rz/sz 握手弹窗、取消即刻退出并可续输下一条命令（无需手按 Ctrl+X）。
	t.Run("real unattached bash rz and sz cancel recovers prompt immediately", func(t *testing.T) {
		rzPath, err := exec.LookPath("rz")
		if err != nil {
			if _, stErr := os.Stat("/opt/homebrew/bin/rz"); stErr == nil {
				rzPath = "/opt/homebrew/bin/rz"
			} else {
				t.Skip("本机缺少 rz")
			}
		}
		szPath, err := exec.LookPath("sz")
		if err != nil {
			if _, stErr := os.Stat("/opt/homebrew/bin/sz"); stErr == nil {
				szPath = "/opt/homebrew/bin/sz"
			} else {
				t.Skip("本机缺少 sz")
			}
		}
		toolDir := filepath.Dir(rzPath)
		if filepath.Dir(szPath) != toolDir {
			toolDir = toolDir + ":" + filepath.Dir(szPath)
		}

		t.Setenv("SHELL", "/bin/zsh")
		s, err := New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		offers := make(chan DirectTransferOffer, 4)
		s.SetDirectTransferHandler(func(o DirectTransferOffer) {
			offers <- o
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

		// 等待外层 zsh 就绪并启动未接入的隔离交互式 Bash（不调用 s.Attach，保持 remote: none）。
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

		workDir := t.TempDir()
		sampleFile := filepath.Join(workDir, "hello file.txt")
		if err := os.WriteFile(sampleFile, []byte("sample-bytes"), 0600); err != nil {
			t.Fatal(err)
		}
		launcher := filepath.Join(workDir, "unattached.sh")
		body := "#!/bin/sh\ncd '" + workDir + "'\nexport PATH='" + toolDir + ":/usr/bin:/bin'\nexport PS1='UNATT> '\nprintf 'UNATT_READY\\n'\nexec /bin/bash --noprofile --norc -i\n"
		if err := os.WriteFile(launcher, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Write([]byte(launcher + "\r")); err != nil {
			t.Fatal(err)
		}
		waitScreen("UNATT_READY")
		waitScreen("UNATT> ")
		if s.SessionDiagnostic().Remote != "none" {
			t.Fatalf("测试前提应为 remote: none，实际: %+v", s.SessionDiagnostic())
		}

		// A. 在未接入 Bash 输入 rz -> 捕获真实 ZRINIT -> 取消 -> 无需手按 Ctrl+X 即可继续执行命令。
		if _, err := s.Write([]byte("rz\r")); err != nil {
			t.Fatal(err)
		}
		var upOffer DirectTransferOffer
		select {
		case upOffer = <-offers:
			if upOffer.Direction != "upload" {
				t.Fatalf("未接入 rz 应触发 upload: %+v", upOffer)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("未接入终端输入 rz 后未识别到有效 ZRINIT 握手")
		}
		s.CancelDirectOffer(upOffer.Token)
		// 等待 rz 退出并释放占用，随后直接输入普通命令。
		time.Sleep(150 * time.Millisecond)
		// 验证取消后无需人工按 Ctrl+X 即可继续执行命令（验证唯一计算结果 RES_42，避免误匹配命令回显）。
		if _, err := s.Write([]byte("printf 'RZ_RES_%d\\n' $((20+22))\r")); err != nil {
			t.Fatal(err)
		}
		waitScreen("RZ_RES_42")

		// B. 在未接入 Bash 输入 sz 'hello file.txt' -> 捕获真实 ZRQINIT -> 取消 -> 立即恢复输入。
		if _, err := s.Write([]byte("sz 'hello file.txt'\r")); err != nil {
			t.Fatal(err)
		}
		var dlOffer DirectTransferOffer
		select {
		case dlOffer = <-offers:
			if dlOffer.Direction != "download" {
				t.Fatalf("未接入 sz 应触发 download: %+v", dlOffer)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("未接入终端输入 sz 后未识别到有效 ZRQINIT 握手")
		}
		s.CancelDirectOffer(dlOffer.Token)
		time.Sleep(150 * time.Millisecond)
		if _, err := s.Write([]byte("printf 'SZ_RES_%d\\n' $((30+12))\r")); err != nil {
			t.Fatal(err)
		}
		waitScreen("SZ_RES_42")
	})

	// 3. 验证选择期间远端超时返回普通提示符（无 s.marker）或分片 5xCAN 时保守作废、归还普通输出且迟到取消/开始零写入；
	// 同时验证接管态下 direct 仍阻断按键/粘贴，以及 Finish/超时候选能立即唤醒阻塞中的 Session.Read 并经正常标记解析。
	t.Run("await selection aborts on plain prompt or split CAN, blocks takeover input, and wakes blocked Read", func(t *testing.T) {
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

		offers := make(chan DirectTransferOffer, 4)
		s := &Session{
			pty:      wFile,
			token:    "loctok",
			marker:   []byte("\x1eWT:loctok:"),
			initSeen: true,
			owner:    ControlHuman,
			send:     func([]byte) {},
		}
		s.SetDirectTransferHandler(func(o DirectTransferOffer) { offers <- o })
		zrinit := buildHexHeader(1, [4]byte{})

		// 3a. 选择期间分片 5xCAN -> 立即作废并交回后续普通提示符，迟到 CancelDirectOffer 不写任何字节。
		if _, err := s.Write([]byte("rz\r")); err != nil {
			t.Fatal(err)
		}
		s.feedOutput(zrinit)
		offerA := <-offers
		// 排空 "rz\r" 写入。
		drainBuf := make([]byte, 128)
		_ = rPipe.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
		_, _ = rPipe.Read(drainBuf)
		_ = rPipe.SetReadDeadline(time.Time{})

		s.feedOutput([]byte{0x18, 0x18})
		s.feedOutput([]byte{0x18, 0x18, 0x18, 0x08, 0x08})
		s.feedOutput([]byte("SPLIT_CAN_PROMPT> "))
		if _, err := s.BeginDirectTransfer(offerA.Token); err == nil {
			t.Fatal("分片 5xCAN 作废后迟到的 BeginDirectTransfer 必须失败")
		}
		s.CancelDirectOffer(offerA.Token) // 绝不能补发任何取消字节！
		s.mu.Lock()
		parsedA := string(s.parsed)
		s.parsed = nil
		s.mu.Unlock()
		if !strings.Contains(parsedA, "SPLIT_CAN_PROMPT> ") {
			t.Fatalf("分片 5xCAN 后应交回普通提示符: %q", parsedA)
		}

		// 3b. 选择期间先吸收分片重发 ZRINIT + XON/CRLF，随后远端超时吐出无 s.marker 的普通 SSH 提示符 -> 保守作废并完整显示提示符。
		if _, err := s.Write([]byte("rz\r")); err != nil {
			t.Fatal(err)
		}
		s.feedOutput(zrinit)
		offerB := <-offers
		_ = rPipe.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
		_, _ = rPipe.Read(drainBuf)
		_ = rPipe.SetReadDeadline(time.Time{})

		// 分片重发 ZRINIT 应被吸收不作废。
		s.feedOutput(append([]byte("\r\n\x11"), zrinit[:10]...))
		s.feedOutput(zrinit[10:])
		s.mu.Lock()
		stillActive := s.direct != nil && s.direct.token == offerB.Token
		s.mu.Unlock()
		if !stillActive {
			t.Fatal("选择期间合法分片重发 ZRINIT 不应作废本次等待")
		}
		// 远端 rz 超时并回到普通 SSH 提示符（无 s.marker）-> 必须保守作废并归还全部普通文本。
		s.feedOutput([]byte("Transfer incomplete\r\nroot@ssh-host:~# "))
		if _, err := s.BeginDirectTransfer(offerB.Token); err == nil {
			t.Fatal("远端返回普通提示符后必须作废等待，拒绝迟到 BeginDirectTransfer")
		}
		s.CancelDirectOffer(offerB.Token)
		s.mu.Lock()
		parsedB := string(s.parsed)
		s.parsed = nil
		s.mu.Unlock()
		if !strings.Contains(parsedB, "root@ssh-host:~# ") {
			t.Fatalf("远端超时返回的普通提示符被吞掉: %q", parsedB)
		}
		// 确认 3a/3b 的迟到 CancelDirectOffer 均未向 PTY 写入任何取消字节。
		_ = rPipe.SetReadDeadline(time.Now().Add(40 * time.Millisecond))
		nExtra, _ := rPipe.Read(drainBuf)
		_ = rPipe.SetReadDeadline(time.Time{})
		if nExtra != 0 {
			t.Fatalf("已作废的免接入等待绝不能向已恢复的 Shell 写入任何字节，实际写入: %q", string(drainBuf[:nExtra]))
		}

		// 3c. ControlHumanTakeover 状态下若进入 direct，仍须阻断按键/粘贴/Write，不得混入协议。
		if _, err := s.Write([]byte("rz\r")); err != nil {
			t.Fatal(err)
		}
		s.feedOutput(zrinit)
		offerC := <-offers
		_ = rPipe.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
		_, _ = rPipe.Read(drainBuf)
		_ = rPipe.SetReadDeadline(time.Time{})

		resvC, err := s.BeginDirectTransfer(offerC.Token)
		if err != nil {
			t.Fatalf("BeginDirectTransfer 失败: %v", err)
		}
		// 并发触发过期/取消不得破坏已经进入 directStreaming 的传输！
		s.CancelDirectOffer(offerC.Token)
		s.mu.Lock()
		stillStreaming := s.direct != nil && s.direct.token == offerC.Token
		s.owner = ControlHumanTakeover
		s.mu.Unlock()
		if !stillStreaming {
			t.Fatal("已进入 directStreaming 后，迟到的 CancelDirectOffer/expireDirectOffer 绝不能破坏传输")
		}
		if !s.OnPaste() {
			t.Fatal("ControlHumanTakeover 下 direct 进行中仍须阻断人工粘贴")
		}
		if _, err := s.Write([]byte("MIXED_INPUT")); err != nil {
			t.Fatal(err)
		}
		_ = rPipe.SetReadDeadline(time.Now().Add(40 * time.Millisecond))
		nMix, _ := rPipe.Read(drainBuf)
		_ = rPipe.SetReadDeadline(time.Time{})
		if nMix != 0 {
			t.Fatalf("ControlHumanTakeover 下 direct 期间绝不能放行人工输入到 PTY: %q", string(drainBuf[:nMix]))
		}
		// 已取消的 ctx 调 WriteTransferCancel 必须受 ctx 约束直接返回且不写任何字节。
		canceledCtx, cancelNow := context.WithCancel(context.Background())
		cancelNow()
		if err := resvC.WriteTransferCancel(canceledCtx); err == nil {
			t.Fatal("已取消 ctx 调用 WriteTransferCancel 应返回错误")
		}
		_ = rPipe.SetReadDeadline(time.Now().Add(40 * time.Millisecond))
		nCanc, _ := rPipe.Read(drainBuf)
		_ = rPipe.SetReadDeadline(time.Time{})
		if nCanc != 0 {
			t.Fatalf("已取消 ctx 下 WriteTransferCancel 不应写入字节: %q", string(drainBuf[:nCanc]))
		}
		resvC.Finish(true, nil)
		// 结束后迟到的 WriteTransferCancel 绝不能写入字节。
		_ = resvC.WriteTransferCancel(context.Background())
		_ = rPipe.SetReadDeadline(time.Now().Add(40 * time.Millisecond))
		nAfterFinish, _ := rPipe.Read(drainBuf)
		_ = rPipe.SetReadDeadline(time.Time{})
		if nAfterFinish != 0 {
			t.Fatalf("Finish 后迟到的 WriteTransferCancel 不应写入字节: %q", string(drainBuf[:nAfterFinish]))
		}

		// 3d. Session.Read 阻塞在空闲 PTY 读端时，Finish 注入带 s.marker 的尾随提示符以及超时候选 '*' 均须无需新输入立即唤醒并经正常解析。
		ptyR, ptyW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer ptyW.Close()
		ptyRFile, err := pollableMaster(ptyR)
		if err != nil {
			_ = ptyR.Close()
			t.Fatal(err)
		}
		defer ptyRFile.Close()

		sRead := &Session{
			pty:      ptyRFile,
			token:    "loctok",
			marker:   []byte("\x1eWT:loctok:"),
			initSeen: true,
			owner:    ControlHuman,
			send:     func([]byte) {},
		}
		sRead.SetDirectTransferHandler(func(o DirectTransferOffer) { offers <- o })

		readOutCh := make(chan string, 4)
		readDone := make(chan struct{})
		go func() {
			defer close(readDone)
			b := make([]byte, 256)
			for {
				n, rErr := sRead.Read(b)
				if n > 0 {
					readOutCh <- string(b[:n])
				}
				if rErr != nil {
					return
				}
			}
		}()
		t.Cleanup(func() {
			_ = ptyW.Close()
			_ = ptyRFile.Close()
			select {
			case <-readDone:
			case <-time.After(2 * time.Second):
			}
		})

		// 让 Session.Read 停在 ptyRFile.Read 上，然后通过 Finish 交付含 s.marker 的尾随提示符。
		time.Sleep(30 * time.Millisecond)
		dDummy := &directTransferSession{
			session: sRead, token: "tok-wake", state: directStreaming,
			dataReady: make(chan struct{}, 1), spaceReady: make(chan struct{}, 1), abortCh: make(chan struct{}),
		}
		sRead.mu.Lock()
		sRead.direct = dDummy
		sRead.mu.Unlock()
		(&DirectReservation{session: sRead, direct: dDummy}).Finish(true, []byte("\x1eWT:loctok:P\x1fWAKE_PROMPT_ONCE$ "))

		select {
		case got := <-readOutCh:
			if strings.Contains(got, "\x1eWT:loctok:") {
				t.Fatalf("Finish 尾随字节绕过了 s.parse 导致本地标记泄漏: %q", got)
			}
			if !strings.Contains(got, "WAKE_PROMPT_ONCE$ ") {
				t.Fatalf("未及时收到尾随提示符: %q", got)
			}
		case <-time.After(1500 * time.Millisecond):
			t.Fatal("Finish 交付尾随提示符后阻塞中的 Session.Read 未及时唤醒")
		}

		// 验证武装状态下收到单个 '*' 且无后续 PTY 字节时，300ms 兜底会立即唤醒阻塞中的 Session.Read 返回 '*'。
		sRead.mu.Lock()
		sRead.directArmed = &directArmedWindow{direction: "upload", expectFrame: 1, expiresAt: time.Now().Add(5 * time.Second)}
		sRead.mu.Unlock()
		if _, err := ptyW.Write([]byte("*")); err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-readOutCh:
			if got != "*" {
				t.Fatalf("候选 '*' 超时刷出内容不符: %q", got)
			}
		case <-time.After(1500 * time.Millisecond):
			t.Fatal("超时候选 '*' 未在无新输入时唤醒阻塞中的 Session.Read")
		}
	})

	// 4. 复现 directCancelling 排队等 s.writeMu 期间收到普通 SSH 提示符或分片 5xCAN 时不得吞提示符且必须零取消写入，
	// 同时验证 parseZmodemHeaderAt(requireHexCRLF=true) 拒绝合法 CRC 后的非法尾字节、接受分片 CRLF 与 Linux CR+0x8a+XON。
	t.Run("directCancelling aborts on plain prompt or split CAN with zero cancel bytes and strict ZHEX tail", func(t *testing.T) {
		// 4a. parseZmodemHeaderAt(requireHexCRLF=true/false) 尾字节校验。
		hexNoCRLF := bytes.TrimRight(buildHexHeader(1, [4]byte{}), "\r\n\x11")
		if _, st := parseZmodemHeaderAt(hexNoCRLF, 1, false); st != hsValid {
			t.Fatalf("requireHexCRLF=false 应接受无 CRLF 的 14-hex 帧头: st=%v", st)
		}
		if _, st := parseZmodemHeaderAt(hexNoCRLF, 1, true); st != hsNeedMore {
			t.Fatalf("requireHexCRLF=true 缺少尾字节应返回 hsNeedMore: st=%v", st)
		}
		if _, st := parseZmodemHeaderAt(append(append([]byte(nil), hexNoCRLF...), '\r'), 1, true); st != hsNeedMore {
			t.Fatalf("requireHexCRLF=true 仅收到 CR 应返回 hsNeedMore: st=%v", st)
		}
		if end, st := parseZmodemHeaderAt(append(append([]byte(nil), hexNoCRLF...), '\r', '\n'), 1, true); st != hsValid || end != len(hexNoCRLF)+2 {
			t.Fatalf("requireHexCRLF=true 应接受 CRLF: st=%v end=%d", st, end)
		}
		if end, st := parseZmodemHeaderAt(append(append([]byte(nil), hexNoCRLF...), '\r', 0x8a, 0x11), 1, true); st != hsValid || end != len(hexNoCRLF)+3 {
			t.Fatalf("requireHexCRLF=true 应接受 Linux CR+0x8a+XON: st=%v end=%d", st, end)
		}
		if _, st := parseZmodemHeaderAt(append(append([]byte(nil), hexNoCRLF...), "XYZ"...), 1, true); st != hsInvalid {
			t.Fatalf("requireHexCRLF=true 合法 CRC 后跟任意文本必须返回 hsInvalid: st=%v", st)
		}
		if _, st := parseZmodemHeaderAt(append(append([]byte(nil), hexNoCRLF...), '\r', 'X'), 1, true); st != hsInvalid {
			t.Fatalf("requireHexCRLF=true 合法 CRC 后跟 CR+非换行必须返回 hsInvalid: st=%v", st)
		}

		// 4b. directCancelling 持 writeMu 阻塞期间喂入无 marker 普通提示符 / 分片 5xCAN + 提示符 / 合法重复握手。
		runCancellingCase := func(name string, feedFn func(s *Session, zrinit []byte), wantPrompt string) {
			t.Helper()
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

			offers := make(chan DirectTransferOffer, 2)
			s := &Session{
				pty:      wFile,
				token:    "loctok",
				marker:   []byte("\x1eWT:loctok:"),
				initSeen: true,
				owner:    ControlHuman,
				send:     func([]byte) {},
			}
			s.SetDirectTransferHandler(func(o DirectTransferOffer) { offers <- o })
			zrinit := buildHexHeader(1, [4]byte{})
			if _, err := s.Write([]byte("rz\r")); err != nil {
				t.Fatal(err)
			}
			s.feedOutput(zrinit)
			offer := <-offers
			drain := make([]byte, 128)
			_ = rPipe.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
			_, _ = rPipe.Read(drain)
			_ = rPipe.SetReadDeadline(time.Time{})

			// 占住 writeMu，异步 CancelDirectOffer 推进到 directCancelling 并阻塞在写锁上。
			s.writeMu.Lock()
			cancelDone := make(chan struct{})
			go func() {
				defer close(cancelDone)
				s.CancelDirectOffer(offer.Token)
			}()
			waitDL := time.Now().Add(2 * time.Second)
			for {
				s.mu.Lock()
				d := s.direct
				var st directState
				if d != nil {
					d.mu.Lock()
					st = d.state
					d.mu.Unlock()
				}
				s.mu.Unlock()
				if d != nil && st == directCancelling {
					break
				}
				if time.Now().After(waitDL) {
					s.writeMu.Unlock()
					t.Fatalf("%s: 等待进入 directCancelling 超时", name)
				}
				time.Sleep(5 * time.Millisecond)
			}

			// 仍持 writeMu 期间先验证合法分片重复握手被吸收而不误作废，再喂入目标输出。
			s.feedOutput(append([]byte("\r\n\x11"), zrinit[:8]...))
			s.feedOutput(zrinit[8:])
			s.mu.Lock()
			stillCancelling := s.direct != nil && s.direct.token == offer.Token
			s.mu.Unlock()
			if !stillCancelling {
				s.writeMu.Unlock()
				t.Fatalf("%s: directCancelling 期间合法重复握手不应误作废", name)
			}

			feedFn(s, zrinit)

			// 未释放 writeMu 前提示符就必须已立即交付且恰好一次。
			s.mu.Lock()
			gotParsed := string(s.parsed)
			s.parsed = nil
			s.mu.Unlock()
			if strings.Count(gotParsed, wantPrompt) != 1 {
				s.writeMu.Unlock()
				t.Fatalf("%s: directCancelling 期间提示符应立即显示且仅显示一次: got=%q want=%q", name, gotParsed, wantPrompt)
			}

			// 释放 writeMu，等待 CancelDirectOffer 完成并断言零取消写入。
			s.writeMu.Unlock()
			select {
			case <-cancelDone:
			case <-time.After(2 * time.Second):
				t.Fatalf("%s: CancelDirectOffer 未在期限内返回", name)
			}
			_ = rPipe.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
			nExtra, _ := rPipe.Read(drain)
			_ = rPipe.SetReadDeadline(time.Time{})
			if nExtra != 0 {
				t.Fatalf("%s: 对端已返回提示符后绝不能向 PTY 写入取消字节，实际写入: %q", name, string(drain[:nExtra]))
			}
		}

		runCancellingCase("plain_ssh_prompt", func(s *Session, _ []byte) {
			s.feedOutput([]byte("root@cancelling-ssh:~# "))
		}, "root@cancelling-ssh:~# ")

		runCancellingCase("split_5xCAN_and_prompt", func(s *Session, _ []byte) {
			s.feedOutput([]byte{0x18, 0x18})
			s.feedOutput([]byte{0x18, 0x18, 0x18, 0x08, 0x08})
			s.feedOutput([]byte("root@split-can:~# "))
		}, "root@split-can:~# ")
	})
}

func TestDirectIntentArgsBackspaceEditing(t *testing.T) {
	newHarness := func(t *testing.T) (*Session, chan DirectTransferOffer) {
		t.Helper()
		rPipe, wPipe, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		wFile, err := pollableMaster(wPipe)
		if err != nil {
			_ = rPipe.Close()
			_ = wPipe.Close()
			t.Fatal(err)
		}
		// 后台持续排空模拟 PTY 写入，避免管道缓冲满阻塞测试，退出时先关写端再回收。
		drainDone := make(chan struct{})
		go func() {
			defer close(drainDone)
			buf := make([]byte, 256)
			for {
				if _, rErr := rPipe.Read(buf); rErr != nil {
					return
				}
			}
		}()
		t.Cleanup(func() {
			_ = wFile.Close()
			_ = rPipe.Close()
			select {
			case <-drainDone:
			case <-time.After(2 * time.Second):
			}
		})

		offers := make(chan DirectTransferOffer, 4)
		s := &Session{
			pty:      wFile,
			token:    "loctok",
			marker:   []byte("\x1eWT:loctok:"),
			initSeen: true,
			owner:    ControlHuman,
			send:     func([]byte) {},
		}
		s.SetDirectTransferHandler(func(o DirectTransferOffer) {
			offers <- o
		})
		return s, offers
	}

	writePerByte := func(t *testing.T, s *Session, seq []byte) {
		t.Helper()
		for i := range seq {
			if _, err := s.Write(seq[i : i+1]); err != nil {
				t.Fatalf("写入第 %d 字节失败: %v", i, err)
			}
		}
	}

	expectNoOffer := func(t *testing.T, offers <-chan DirectTransferOffer, msg string) {
		t.Helper()
		select {
		case o := <-offers:
			t.Fatalf("%s: 意外触发选择弹窗: %+v", msg, o)
		case <-time.After(30 * time.Millisecond):
		}
	}

	zrinit := buildHexHeader(1, [4]byte{})
	zrqinit := buildHexHeader(0, [4]byte{})
	badCRC := []byte("**\x18B0000000000ffff\r\n\x11")

	t.Run("sz_per_byte_DEL_correction_triggers_once_and_rejects_wrong_handshake", func(t *testing.T) {
		s, offers := newHarness(t)
		// 复现实测路径：逐字输入 "sz dsh.pnx" + DEL + "g" + Enter。
		writePerByte(t, s, append([]byte("sz dsh.pnx"), 0x7f, 'g', '\r'))

		// 错误方向握手（ZRINIT）和坏 CRC 均不得触发。
		s.feedOutput(zrinit)
		s.feedOutput(badCRC)
		expectNoOffer(t, offers, "sz 纠错后错误握手或坏 CRC 不得触发")
		s.mu.Lock()
		s.parsed = nil
		s.mu.Unlock()

		// 合法 ZRQINIT 分片到达并重发：只触发一次 download，且不向终端泄漏协议字节。
		s.feedOutput(zrqinit[:6])
		s.feedOutput(zrqinit[6:14])
		s.feedOutput(zrqinit[14:])
		s.feedOutput(zrqinit)

		var got DirectTransferOffer
		select {
		case got = <-offers:
			if got.Direction != "download" || got.Token == "" {
				t.Fatalf("退格纠错后触发事件异常: %+v", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("sz dsh.pnx + DEL + g + Enter 后未触发下载选择")
		}
		expectNoOffer(t, offers, "重发 ZRQINIT 不得重复弹窗")

		s.mu.Lock()
		screen := string(s.parsed)
		s.mu.Unlock()
		if strings.Contains(screen, "\x18B00") {
			t.Fatalf("有效 ZRQINIT 握手帧泄漏到终端显示: %q", screen)
		}
		s.CancelDirectOffer(got.Token)
	})

	t.Run("sz_consecutive_backspaces_BS_and_kitty_DEL", func(t *testing.T) {
		cases := []struct {
			name string
			send func(t *testing.T, s *Session)
		}{
			{
				name: "consecutive_DEL_in_args",
				send: func(t *testing.T, s *Session) {
					writePerByte(t, s, append([]byte("sz dsh.pnx"), 0x7f, 0x7f, 0x7f, 'p', 'n', 'g', '\r'))
				},
			},
			{
				name: "BS_0x08_in_args",
				send: func(t *testing.T, s *Session) {
					writePerByte(t, s, append([]byte("sz dsh.pnx"), 0x08, 'g', '\r'))
				},
			},
			{
				name: "utf8_arg_then_ASCII_DEL",
				send: func(t *testing.T, s *Session) {
					writePerByte(t, s, append([]byte("sz 样本.pnx"), 0x7f, 'g', '\r'))
				},
			},
			{
				name: "kitty_DEL_and_Enter",
				send: func(t *testing.T, s *Session) {
					writePerByte(t, s, []byte("sz dsh.pnx"))
					if _, err := s.Write([]byte("\x1b[127u")); err != nil {
						t.Fatal(err)
					}
					writePerByte(t, s, []byte("g"))
					if _, err := s.Write([]byte("\x1b[13u")); err != nil {
						t.Fatal(err)
					}
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				s, offers := newHarness(t)
				tc.send(t, s)
				s.feedOutput(zrqinit)
				select {
				case got := <-offers:
					if got.Direction != "download" {
						t.Fatalf("方向不符: %+v", got)
					}
					s.CancelDirectOffer(got.Token)
				case <-time.After(2 * time.Second):
					t.Fatalf("%s 未触发下载选择", tc.name)
				}
				expectNoOffer(t, offers, tc.name+" 只能触发一次")
			})
		}
	})

	t.Run("delete_separator_to_unrelated_and_recover_on_next_line", func(t *testing.T) {
		unrelated := []struct {
			name string
			seq  []byte
		}{
			{
				name: "sz_space_a_del_del_x_becomes_szx",
				seq:  append([]byte("sz a"), 0x7f, 0x7f, 'x', '\r'),
			},
			{
				name: "sz_space_a_3del_h_becomes_sh",
				seq:  append([]byte("sz a"), 0x7f, 0x7f, 0x7f, 'h', '\r'),
			},
			{
				name: "sz_space_a_4del_echo_hi",
				seq:  append([]byte("sz a"), 0x7f, 0x7f, 0x7f, 0x7f, 'e', 'c', 'h', 'o', ' ', 'h', 'i', '\r'),
			},
			{
				name: "sz_utf8_del_del_x_becomes_szx",
				seq:  append([]byte("sz 样"), 0x7f, 0x7f, 'x', '\r'),
			},
			{
				name: "rz_space_a_del_del_x_becomes_rzx",
				seq:  append([]byte("rz a"), 0x7f, 0x7f, 'x', '\r'),
			},
		}

		for _, tc := range unrelated {
			t.Run(tc.name, func(t *testing.T) {
				s, offers := newHarness(t)
				writePerByte(t, s, tc.seq)
				s.feedOutput(zrqinit)
				s.feedOutput(zrinit)
				expectNoOffer(t, offers, tc.name+" 改成无关命令后不得触发")

				// 下一行正常输入 sz dsh.png 必须恢复正常触发且只触发一次。
				writePerByte(t, s, []byte("sz dsh.png\r"))
				s.feedOutput(zrqinit)
				select {
				case got := <-offers:
					if got.Direction != "download" {
						t.Fatalf("下一行 sz 方向不符: %+v", got)
					}
					s.CancelDirectOffer(got.Token)
				case <-time.After(2 * time.Second):
					t.Fatalf("%s 后下一行 sz dsh.png 未触发下载选择", tc.name)
				}
			})
		}
	})

	t.Run("rz_args_backspace_and_switch_command_after_clearing_prefix", func(t *testing.T) {
		s, offers := newHarness(t)
		// rz 带参数退格纠错 -> 仅接受 ZRINIT，拒绝 ZRQINIT。
		writePerByte(t, s, append([]byte("rz -x"), 0x7f, 'e', '\r'))
		s.feedOutput(zrqinit)
		expectNoOffer(t, offers, "rz 纠错后不得接受 ZRQINIT")
		s.feedOutput(zrinit)
		select {
		case got := <-offers:
			if got.Direction != "upload" {
				t.Fatalf("rz 参数纠错应触发 upload: %+v", got)
			}
			s.CancelDirectOffer(got.Token)
		case <-time.After(2 * time.Second):
			t.Fatal("rz -x + DEL + e + Enter 未触发上传选择")
		}

		// 清空 rz a 后改为 sz dsh.png（包含空行多按一次 DEL）-> 触发 download。
		s2, offers2 := newHarness(t)
		seq := append([]byte("rz a"), 0x7f, 0x7f, 0x7f, 0x7f, 0x7f)
		seq = append(seq, []byte("sz dsh.png\r")...)
		writePerByte(t, s2, seq)
		s2.feedOutput(zrinit)
		expectNoOffer(t, offers2, "改为 sz 后不得接受 ZRINIT")
		s2.feedOutput(zrqinit)
		select {
		case got := <-offers2:
			if got.Direction != "download" {
				t.Fatalf("改输 sz 后应触发 download: %+v", got)
			}
			s2.CancelDirectOffer(got.Token)
		case <-time.After(2 * time.Second):
			t.Fatal("清空 rz 后改输 sz dsh.png 未触发下载选择")
		}
	})

	t.Run("conservative_guards_reject_cursor_edit_tab_paste_and_unrelated_prefix", func(t *testing.T) {
		blocked := []struct {
			name string
			send func(t *testing.T, s *Session)
		}{
			{
				name: "arrow_left_cursor_edit",
				send: func(t *testing.T, s *Session) {
					writePerByte(t, s, []byte("sz dsh.pnx"))
					if _, err := s.Write([]byte("\x1b[D")); err != nil {
						t.Fatal(err)
					}
					writePerByte(t, s, []byte("g\r"))
				},
			},
			{
				name: "ctrl_a_move_to_start",
				send: func(t *testing.T, s *Session) {
					writePerByte(t, s, append([]byte("sz dsh.png"), 0x01, 'x', '\r'))
				},
			},
			{
				name: "ctrl_w_word_delete",
				send: func(t *testing.T, s *Session) {
					writePerByte(t, s, append([]byte("sz dsh.pnx"), 0x17, 'g', '\r'))
				},
			},
			{
				name: "tab_completion_then_DEL",
				send: func(t *testing.T, s *Session) {
					writePerByte(t, s, append([]byte("sz "), '\t', 0x7f, 'x', '\r'))
				},
			},
			{
				name: "bracketed_paste_sz",
				send: func(t *testing.T, s *Session) {
					if _, err := s.Write([]byte("\x1b[200~sz dsh.png\x1b[201~\r")); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name: "unrelated_prefix_then_backspaces_then_sz",
				send: func(t *testing.T, s *Session) {
					writePerByte(t, s, append([]byte("echo "), 0x7f, 0x7f, 0x7f, 0x7f, 0x7f, 's', 'z', ' ', 'a', '\r'))
				},
			},
		}

		for _, tc := range blocked {
			t.Run(tc.name, func(t *testing.T) {
				s, offers := newHarness(t)
				tc.send(t, s)
				s.feedOutput(zrqinit)
				s.feedOutput(zrinit)
				expectNoOffer(t, offers, tc.name+" 必须保守拒绝，不得触发")
			})
		}
	})
}
