// 本文件实现 ZMODEM 双向有界转发引擎，负责握手顺序、安全过滤、背压、进度、收尾超时与至多一次取消。
package zmodem

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

const (
	bridgeChunkSize        = 16 << 10 // 16 KiB 有界转发块
	maxInitialHandshakeOut = 4 << 10  // 握手首帧前允许的最大累积字节上限
	defaultHandshakeWait   = 15 * time.Second
	defaultIdleStallLimit  = 60 * time.Second
	defaultFinishDrainWait = 5 * time.Second // 双方 ZFIN 后等待 EOF 的收尾上限
)

// PeerEndpoint 表示参与 ZMODEM 双向转发的一端（本机工具或远端会话分流）。
type PeerEndpoint struct {
	Name       string
	Reader     io.Reader
	Writer     func(ctx context.Context, p []byte) error
	CloseWrite func()
	// CloseRead 仅停止本地读端阻塞（不向对端发送取消序列），用于双方 ZFIN 正常收尾。
	CloseRead func()
	// OnCancel 负责向仍在协议中的对端发送取消并中止读端；仅在异常或取消时至多调用一次。
	OnCancel func()
}

// BridgeOptions 控制单次 ZMODEM 双向转发的约束与回调。
type BridgeOptions struct {
	Filter         FilterConfig
	HandshakeWait  time.Duration
	IdleStallLimit time.Duration
	FinishWait     time.Duration
	DirectReceiver bool // 免接入上传：远端接收端不关闭 PTY，收到接收端 ZFIN 即停止读取并保留尾随提示符
	DirectSender   bool // 免接入下载：远端发送端不关闭 PTY，收到 OO 或双方 ZFIN 后非 OO 输出即停止读取并保留尾随提示符
	StartSender    func(ctx context.Context) (PeerEndpoint, error)
	OnProgress     func(transferred, total int64, retransmits int)
}

// BridgeResult 记录双向转发阶段观测到的协议状态。
type BridgeResult struct {
	SenderZFIN   bool
	ReceiverZFIN bool
	SenderOO     bool
	Retransmits  int
	Transferred  int64
	FileInfo     ZFileInfo
	Trailing     []byte
}

// Bridge 先等待接收端合法 ZRINIT，再启动发送端并执行经安全过滤器校验的双向有界转发。
func Bridge(ctx context.Context, receiver PeerEndpoint, opts BridgeOptions) (BridgeResult, error) {
	hsWait := opts.HandshakeWait
	if hsWait <= 0 {
		hsWait = defaultHandshakeWait
	}
	idleLimit := opts.IdleStallLimit
	if idleLimit <= 0 {
		idleLimit = defaultIdleStallLimit
	}
	finishWait := opts.FinishWait
	if finishWait <= 0 {
		finishWait = defaultFinishDrainWait
	}
	if opts.StartSender == nil {
		return BridgeResult{}, errors.New("缺少发送端启动回调")
	}

	bCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var cancelRecvOnce sync.Once
	cancelReceiver := func() {
		cancelRecvOnce.Do(func() {
			if receiver.OnCancel != nil {
				receiver.OnCancel()
			}
		})
	}

	var mu sync.Mutex
	state := FilterState{}
	var observedFile ZFileInfo
	var trailing []byte
	var directSenderDone bool
	var lastProgressAt time.Time
	lastActivity := time.Now()
	var zfinBothAt time.Time

	touchActivity := func() {
		mu.Lock()
		lastActivity = time.Now()
		mu.Unlock()
	}

	reportProgress := func(force bool) {
		if opts.OnProgress == nil {
			return
		}
		mu.Lock()
		now := time.Now()
		if !force && now.Sub(lastProgressAt) < 100*time.Millisecond {
			mu.Unlock()
			return
		}
		lastProgressAt = now
		cur := state.CurrentOffset
		retrans := state.Retransmits
		total := opts.Filter.ExpectedSize
		if total < 0 && observedFile.HasSize {
			total = observedFile.Size
		}
		mu.Unlock()
		if total >= 0 && cur > total {
			cur = total
		}
		opts.OnProgress(cur, total, retrans)
	}

	// 1. 构造接收端 -> 发送端过滤器，先读取并验证接收端的有效 ZRINIT（有界缓冲，防无限累积）。
	zrinitReady := make(chan struct{})
	var zrinitOnce sync.Once
	recvFilter := NewStreamFilter(DirReceiverToSender, opts.Filter)
	recvFilter.StopAfterZFIN = opts.DirectReceiver
	recvFilter.OnFrame = func(_ StreamDirection, h Header) error {
		touchActivity()
		mu.Lock()
		defer mu.Unlock()
		switch h.Type {
		case ZRINIT:
			state.SawValidZRINIT = true
			zrinitOnce.Do(func() { close(zrinitReady) })
		case ZRPOS:
			pos := int64(h.Position())
			if pos < state.MaxSentOffset {
				state.Retransmits++
			}
			state.CurrentOffset = pos
		case ZFIN:
			state.ReceiverZFIN = true
			if state.SenderZFIN && zfinBothAt.IsZero() {
				zfinBothAt = time.Now()
			}
		case ZABORT, ZCAN:
			return ErrPeerCancelled
		case ZFERR:
			return errors.New("接收端报告严重文件错误 (ZFERR)")
		case ZSKIP:
			return errors.New("接收端跳过文件 (ZSKIP)")
		}
		return nil
	}

	type readResult struct {
		data []byte
		err  error
	}
	hsResultCh := make(chan readResult, 1)
	go func() {
		var initialOut []byte
		buf := make([]byte, 4096)
		for {
			n, err := receiver.Reader.Read(buf)
			if n > 0 {
				filtered, ferr := recvFilter.Feed(buf[:n])
				if len(filtered) > 0 {
					if len(initialOut)+len(filtered) > maxInitialHandshakeOut {
						hsResultCh <- readResult{err: errors.New("接收端握手阶段输出超出允许上限")}
						return
					}
					initialOut = append(initialOut, filtered...)
				}
				if ferr != nil {
					hsResultCh <- readResult{err: ferr}
					return
				}
				select {
				case <-zrinitReady:
					hsResultCh <- readResult{data: initialOut}
					return
				default:
				}
			}
			if err != nil {
				hsResultCh <- readResult{err: fmt.Errorf("等待接收端 ZRINIT 时读取失败: %w", err)}
				return
			}
		}
	}()

	var initialZRINIT []byte
	hsTimer := time.NewTimer(hsWait)
	select {
	case res := <-hsResultCh:
		hsTimer.Stop()
		if res.err != nil {
			cancelReceiver()
			return BridgeResult{}, res.err
		}
		initialZRINIT = res.data
	case <-hsTimer.C:
		cancel()
		cancelReceiver()
		<-hsResultCh // 回收握手读取协程后再返回。
		return BridgeResult{}, errors.New("等待接收端合法 ZRINIT 握手超时")
	case <-bCtx.Done():
		hsTimer.Stop()
		cancelReceiver()
		<-hsResultCh
		return BridgeResult{}, bCtx.Err()
	}

	// 2. 确认接收端合法 ZRINIT 后，再启动发送端（远端发送端在 StartSender 内等待自身握手就绪）。
	sender, err := opts.StartSender(bCtx)
	if err != nil {
		cancelReceiver()
		return BridgeResult{}, fmt.Errorf("启动发送端失败: %w", err)
	}

	var cancelSendOnce sync.Once
	cancelSender := func() {
		cancelSendOnce.Do(func() {
			if sender.OnCancel != nil {
				sender.OnCancel()
			}
		})
	}
	cancelBoth := func() {
		cancelSender()
		cancelReceiver()
	}

	// 3. 构造发送端 -> 接收端过滤器，严格限制单文件与禁止命令帧。
	sendFilter := NewStreamFilter(DirSenderToReceiver, opts.Filter)
	sendFilter.StopAfterOO = opts.DirectSender
	sendFilter.CanExpectOO = func() bool {
		mu.Lock()
		defer mu.Unlock()
		return state.SenderZFIN && state.ReceiverZFIN
	}
	sendFilter.OnOO = func() {
		mu.Lock()
		state.SenderOO = true
		directSenderDone = true
		mu.Unlock()
		touchActivity()
	}
	sendFilter.OnNonOOAfterZFIN = func() {
		mu.Lock()
		directSenderDone = true
		mu.Unlock()
		touchActivity()
	}
	sendFilter.OnZFile = func(info ZFileInfo) error {
		mu.Lock()
		observedFile = info
		mu.Unlock()
		reportProgress(true)
		return nil
	}
	sendFilter.OnFrame = func(_ StreamDirection, h Header) error {
		touchActivity()
		mu.Lock()
		defer mu.Unlock()
		switch h.Type {
		case ZFILE:
			state.FileCount++
			if state.FileCount > 1 {
				return errors.New("安全策略拒绝多文件传输（检测到第二个 ZFILE 帧）")
			}
		case ZEOF:
			eofPos := int64(h.Position())
			expSize := opts.Filter.ExpectedSize
			if expSize < 0 && observedFile.HasSize {
				expSize = observedFile.Size
			}
			if expSize >= 0 && eofPos != expSize {
				return fmt.Errorf("ZEOF 长度 %d 与源文件长度 %d 不符", eofPos, expSize)
			}
			state.CurrentOffset = eofPos
			if eofPos > state.MaxSentOffset {
				state.MaxSentOffset = eofPos
			}
		case ZFIN:
			state.SenderZFIN = true
			if state.ReceiverZFIN && zfinBothAt.IsZero() {
				zfinBothAt = time.Now()
			}
		case ZABORT, ZCAN:
			return ErrPeerCancelled
		case ZFERR:
			return errors.New("发送端报告严重文件错误 (ZFERR)")
		}
		return nil
	}
	sendFilter.OnData = func(offset int64, decodedLen int) error {
		touchActivity()
		next := offset + int64(decodedLen)
		mu.Lock()
		state.CurrentOffset = next
		if next > state.MaxSentOffset {
			state.MaxSentOffset = next
		}
		mu.Unlock()
		reportProgress(false)
		return nil
	}

	// 4. 启动停滞与收尾双重看门狗：既防传输中途卡死，也防双方 ZFIN 后对端不关 EOF 导致 wg.Wait 无限等待。
	stallDone := make(chan struct{})
	var stallErr error
	var stallMu sync.Mutex
	var watchWG sync.WaitGroup
	watchWG.Add(1)
	go func() {
		defer watchWG.Done()
		step := min(200*time.Millisecond, idleLimit/4+time.Millisecond)
		if step > finishWait/4+time.Millisecond {
			step = finishWait/4 + time.Millisecond
		}
		ticker := time.NewTicker(step)
		defer ticker.Stop()
		for {
			select {
			case <-stallDone:
				return
			case <-bCtx.Done():
				return
			case <-ticker.C:
				mu.Lock()
				idle := time.Since(lastActivity)
				bothZFIN := state.SenderZFIN && state.ReceiverZFIN
				zfinElapsed := time.Duration(0)
				if !zfinBothAt.IsZero() {
					zfinElapsed = time.Since(zfinBothAt)
				}
				mu.Unlock()
				if bothZFIN {
					if opts.DirectSender {
						grace := min(finishWait, 1*time.Second)
						if zfinElapsed >= grace {
							// 双方已正常交换 ZFIN：仅关闭本地写端与本地读端，绝不调用 cancelSender() 向已结束远端写 CAN。
							if receiver.CloseWrite != nil {
								receiver.CloseWrite()
							}
							if sender.CloseRead != nil {
								sender.CloseRead()
							}
							return
						}
						continue
					}
					if zfinElapsed >= finishWait {
						if receiver.CloseWrite != nil {
							receiver.CloseWrite()
						}
						if sender.CloseWrite != nil {
							sender.CloseWrite()
						}
						if receiver.CloseRead != nil || sender.CloseRead != nil {
							if receiver.CloseRead != nil {
								receiver.CloseRead()
							}
							if sender.CloseRead != nil {
								sender.CloseRead()
							}
						} else {
							cancel()
							cancelBoth()
						}
						return
					}
					continue
				}
				if idle >= idleLimit {
					stallMu.Lock()
					stallErr = errors.New("ZMODEM 传输停滞超时")
					stallMu.Unlock()
					cancel()
					cancelBoth()
					return
				}
			}
		}
	}()

	var firstErr error
	var errOnce sync.Once
	recordErr := func(e error) {
		if e == nil {
			return
		}
		errOnce.Do(func() {
			firstErr = e
			cancel()
			cancelBoth()
		})
	}

	// 5. 先将已验证的初始 ZRINIT 交付发送端，再并发执行两个方向的有界转发。
	if len(initialZRINIT) > 0 {
		if err := writeAll(bCtx, sender.Writer, initialZRINIT); err != nil {
			recordErr(fmt.Errorf("向发送端交付初始 ZRINIT 失败: %w", err))
		}
	}

	stopCancel := context.AfterFunc(bCtx, cancelBoth)

	var wg sync.WaitGroup
	wg.Add(2)

	// 发送端 -> 过滤器 -> 接收端
	go func() {
		defer wg.Done()
		buf := make([]byte, bridgeChunkSize)
		for {
			n, err := sender.Reader.Read(buf)
			if n > 0 {
				filtered, ferr := sendFilter.Feed(buf[:n])
				if len(filtered) > 0 {
					if werr := writeAll(bCtx, receiver.Writer, filtered); werr != nil {
						mu.Lock()
						done := state.SenderZFIN && state.ReceiverZFIN
						mu.Unlock()
						if done {
							return
						}
						recordErr(fmt.Errorf("写入接收端失败: %w", werr))
						return
					}
				}
				if ferr != nil {
					recordErr(ferr)
					return
				}
				if opts.DirectSender {
					mu.Lock()
					sDone := directSenderDone
					mu.Unlock()
					if sDone {
						if rem := sendFilter.Remaining(); len(rem) > 0 {
							mu.Lock()
							trailing = append(trailing, rem...)
							mu.Unlock()
						}
						if receiver.CloseWrite != nil {
							receiver.CloseWrite()
						}
						return
					}
				}
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					if receiver.CloseWrite != nil {
						receiver.CloseWrite()
					}
					return
				}
				mu.Lock()
				done := state.SenderZFIN && state.ReceiverZFIN
				mu.Unlock()
				if done {
					if receiver.CloseWrite != nil {
						receiver.CloseWrite()
					}
					return
				}
				recordErr(fmt.Errorf("读取发送端失败: %w", err))
				return
			}
		}
	}()

	// 接收端 -> 过滤器 -> 发送端
	go func() {
		defer wg.Done()
		buf := make([]byte, bridgeChunkSize)
		for {
			n, err := receiver.Reader.Read(buf)
			if n > 0 {
				filtered, ferr := recvFilter.Feed(buf[:n])
				if len(filtered) > 0 {
					if werr := writeAll(bCtx, sender.Writer, filtered); werr != nil {
						mu.Lock()
						done := state.SenderZFIN && state.ReceiverZFIN
						mu.Unlock()
						if done {
							return
						}
						recordErr(fmt.Errorf("写入发送端失败: %w", werr))
						return
					}
				}
				if ferr != nil {
					recordErr(ferr)
					return
				}
				if opts.DirectReceiver {
					mu.Lock()
					rZFIN := state.ReceiverZFIN
					mu.Unlock()
					if rZFIN {
						if rem := recvFilter.Remaining(); len(rem) > 0 {
							mu.Lock()
							trailing = append(trailing, rem...)
							mu.Unlock()
						}
						return
					}
				}
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					if sender.CloseWrite != nil {
						sender.CloseWrite()
					}
					return
				}
				mu.Lock()
				done := state.SenderZFIN && state.ReceiverZFIN
				mu.Unlock()
				if done {
					if sender.CloseWrite != nil {
						sender.CloseWrite()
					}
					return
				}
				recordErr(fmt.Errorf("读取接收端失败: %w", err))
				return
			}
		}
	}()

	// 必须先收回所有后台转发协程和看门狗，再返回给上层，确保之后不再有任何后台写者写入 PTY。
	wg.Wait()
	stopCancel()
	close(stallDone)
	watchWG.Wait()
	reportProgress(true)

	mu.Lock()
	res := BridgeResult{
		SenderZFIN:   state.SenderZFIN,
		ReceiverZFIN: state.ReceiverZFIN,
		SenderOO:     state.SenderOO,
		Retransmits:  state.Retransmits,
		Transferred:  state.CurrentOffset,
		FileInfo:     observedFile,
		Trailing:     trailing,
	}
	mu.Unlock()

	stallMu.Lock()
	sErr := stallErr
	stallMu.Unlock()
	if sErr != nil {
		return res, sErr
	}
	if firstErr != nil {
		return res, firstErr
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}
	if !res.SenderZFIN || !res.ReceiverZFIN {
		return res, fmt.Errorf("ZMODEM 协议未正常收尾（sender_zfin=%t receiver_zfin=%t）", res.SenderZFIN, res.ReceiverZFIN)
	}
	return res, nil
}

func writeAll(ctx context.Context, w func(context.Context, []byte) error, data []byte) error {
	for len(data) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := min(len(data), bridgeChunkSize)
		if err := w(ctx, data[:n]); err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}
