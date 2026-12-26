// Package zmodem 实现受约束的单文件 ZMODEM 协议检验、双向转发及原子发布。
package zmodem

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"strconv"
	"strings"
)

// ZMODEM 控制字符与帧头编码标识。
const (
	ZPAD   byte = '*'  // 0x2a
	ZDLE   byte = 0x18 // Ctrl-X / CAN
	ZBIN   byte = 'A'  // 16 位 CRC 二进制帧头
	ZHEX   byte = 'B'  // 16 位 CRC 十六进制帧头
	ZBIN32 byte = 'C'  // 32 位 CRC 二进制帧头

	ZCRCE byte = 'h' // CRC 紧随，帧结束，后接新帧头
	ZCRCG byte = 'i' // CRC 紧随，帧继续，无需 ZACK
	ZCRCQ byte = 'j' // CRC 紧随，帧继续，需要 ZACK
	ZCRCW byte = 'k' // CRC 紧随，帧结束，需要 ZACK
	ZRUB0 byte = 'l' // 解码为 0x7f
	ZRUB1 byte = 'm' // 解码为 0xff
)

// ZMODEM 帧类型常量。
const (
	ZRQINIT    uint8 = 0
	ZRINIT     uint8 = 1
	ZSINIT     uint8 = 2
	ZACK       uint8 = 3
	ZFILE      uint8 = 4
	ZSKIP      uint8 = 5
	ZNAK       uint8 = 6
	ZABORT     uint8 = 7
	ZFIN       uint8 = 8
	ZRPOS      uint8 = 9
	ZDATA      uint8 = 10
	ZEOF       uint8 = 11
	ZFERR      uint8 = 12
	ZCRC       uint8 = 13
	ZCHALLENGE uint8 = 14
	ZCOMPL     uint8 = 15
	ZCAN       uint8 = 16
	ZFREECNT   uint8 = 17
	ZCOMMAND   uint8 = 18
	ZSTDERR    uint8 = 19
)

// ErrPeerCancelled 表示对端发送了 ZMODEM 取消序列（连续 CAN）或中止帧。
var ErrPeerCancelled = errors.New("对端已取消 ZMODEM 传输")

// StreamDirection 区分单向协议流的发送方角色。
type StreamDirection uint8

const (
	DirSenderToReceiver StreamDirection = iota
	DirReceiverToSender
)

// Header 描述一个已通过 CRC 校验的 ZMODEM 帧头。
type Header struct {
	Encoding byte    // ZHEX / ZBIN / ZBIN32
	Type     uint8   // ZRQINIT .. ZSTDERR
	Data     [4]byte // ZP0..ZP3 或 ZF3..ZF0
	Raw      []byte  // 原始线路字节，供检验通过后原样转发
}

// Position 以小端 32 位无符号整数读取 ZDATA/ZRPOS/ZEOF/ZACK 的文件偏移。
func (h Header) Position() uint32 {
	return binary.LittleEndian.Uint32(h.Data[:])
}

// ZFileInfo 是从 ZFILE 数据子包解析出的文件元数据。
type ZFileInfo struct {
	Name    string
	HasSize bool
	Size    int64
}

// ParseZFilePayload 解析 ZFILE 子包载荷（"name\0[length [mtime ...]]"）并做严格安全检查。
func ParseZFilePayload(payload []byte) (ZFileInfo, error) {
	nul := bytes.IndexByte(payload, 0)
	if nul <= 0 {
		return ZFileInfo{}, errors.New("ZFILE 文件头缺少合法文件名")
	}
	name := string(payload[:nul])
	if err := validateWireFilename(name); err != nil {
		return ZFileInfo{}, err
	}
	info := ZFileInfo{Name: name}
	rest := payload[nul+1:]
	if end := bytes.IndexByte(rest, 0); end >= 0 {
		rest = rest[:end]
	}
	fields := strings.Fields(string(rest))
	if len(fields) > 0 {
		size, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil || size < 0 {
			return ZFileInfo{}, fmt.Errorf("ZFILE 声明的文件长度非法: %q", fields[0])
		}
		info.HasSize = true
		info.Size = size
	}
	return info, nil
}

func validateWireFilename(name string) error {
	if name == "" || name == "." || name == ".." {
		return fmt.Errorf("拒绝非法文件名: %q", name)
	}
	if strings.HasPrefix(name, "/") || strings.Contains(name, "/") || strings.Contains(name, `\`) {
		return fmt.Errorf("拒绝包含路径分隔符或绝对路径的文件名: %q", name)
	}
	for i := 0; i < len(name); i++ {
		if name[i] == 0 || name[i] < 0x20 || name[i] == 0x7f {
			return errors.New("拒绝包含控制字符的文件名")
		}
	}
	return nil
}

// CRC16 计算 ZMODEM 使用的 CRC-16/XMODEM（多项式 0x1021，初值 0）。
func CRC16(data []byte) uint16 {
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

// EncodeHexHeader 构造合法的 ZHEX 帧头（用于测试及握手构造）。
func EncodeHexHeader(frameType uint8, data [4]byte) []byte {
	raw := [5]byte{frameType, data[0], data[1], data[2], data[3]}
	crc := CRC16(raw[:])
	full := [7]byte{raw[0], raw[1], raw[2], raw[3], raw[4], byte(crc >> 8), byte(crc)}
	var out bytes.Buffer
	out.Write([]byte{ZPAD, ZPAD, ZDLE, ZHEX})
	out.WriteString(hex.EncodeToString(full[:]))
	out.WriteString("\r\n")
	if frameType != ZFIN && frameType != ZACK {
		out.WriteByte(0x11)
	}
	return out.Bytes()
}

// EncodeBin32Header 构造合法的 ZBIN32 帧头。
func EncodeBin32Header(frameType uint8, data [4]byte) []byte {
	raw := [5]byte{frameType, data[0], data[1], data[2], data[3]}
	sum := crc32.ChecksumIEEE(raw[:])
	var full [9]byte
	copy(full[:5], raw[:])
	binary.LittleEndian.PutUint32(full[5:], sum)
	var out bytes.Buffer
	out.Write([]byte{ZPAD, ZDLE, ZBIN32})
	for _, b := range full {
		appendZDLE(&out, b)
	}
	return out.Bytes()
}

// EncodeSubpacket 构造带 CRC16 或 CRC32 的 ZMODEM 数据子包。
func EncodeSubpacket(payload []byte, frameEnd byte, useCRC32 bool) []byte {
	var out bytes.Buffer
	for _, b := range payload {
		appendZDLE(&out, b)
	}
	out.WriteByte(ZDLE)
	out.WriteByte(frameEnd)
	withEnd := append(append([]byte(nil), payload...), frameEnd)
	if useCRC32 {
		sum := crc32.ChecksumIEEE(withEnd)
		var crcBytes [4]byte
		binary.LittleEndian.PutUint32(crcBytes[:], sum)
		for _, b := range crcBytes {
			appendZDLE(&out, b)
		}
	} else {
		sum := CRC16(withEnd)
		appendZDLE(&out, byte(sum>>8))
		appendZDLE(&out, byte(sum))
	}
	return out.Bytes()
}

func appendZDLE(out *bytes.Buffer, b byte) {
	switch b {
	case ZDLE, 0x10, 0x11, 0x13, 0x90, 0x91, 0x93:
		out.WriteByte(ZDLE)
		out.WriteByte(b ^ 0x40)
	case 0x7f:
		out.WriteByte(ZDLE)
		out.WriteByte(ZRUB0)
	case 0xff:
		out.WriteByte(ZDLE)
		out.WriteByte(ZRUB1)
	default:
		out.WriteByte(b)
	}
}

// FilterConfig 配置单次单文件 ZMODEM 传输的安全边界。
type FilterConfig struct {
	ExpectedFilename      string
	AllowProtocolFilename bool // 免接入下载允许在首帧 ZFILE 到达时采纳经安全校验的单一协议文件名
	ExpectedSize          int64
	MaxFileSize           int64
}

// FilterState 在双向过滤器之间共享的进度与结束态。
type FilterState struct {
	FileCount      int
	SenderZFIN     bool
	ReceiverZFIN   bool
	SenderOO       bool
	MaxSentOffset  int64
	CurrentOffset  int64
	Retransmits    int
	SawValidZRINIT bool
}

type parseMode uint8

const (
	modeSeekHeader parseMode = iota
	modeSubpacket
)

const (
	maxSubpacketRaw = 64 << 10 // 单子包线路缓冲上限
	maxNoiseBuffer  = 8 << 10  // 帧间允许的最大前导缓冲
	maxZPADRun      = 8        // 合法帧头前导 ZPAD 连续个数上限，防止无限 needMore
)

// StreamFilter 按帧校验一个方向的 ZMODEM 字节流，并在放行前拦截越权帧、多文件、路径穿越和命令帧。
type StreamFilter struct {
	dir              StreamDirection
	cfg              FilterConfig
	buf              []byte
	mode             parseMode
	curHeader        Header
	dataOffset       int64  // 当前 ZDATA 帧的 64 位偏移，避免 uint32 回绕
	pendingRaw       []byte // 用于 ZFILE / ZSINIT 在完整子包校验通过前暂存帧头与子包
	useCRC32         bool
	verifiedFile     bool // 发送方向必须先完成唯一合法 ZFILE 校验才允许 ZDATA/ZEOF
	zfileCount       int
	observedFile     ZFileInfo
	StopAfterZFIN    bool // 免接入接收端：解析完 ZFIN 后保留剩余普通输出供归还终端
	StopAfterOO      bool // 免接入发送端：解析完 OO 或 ZFIN 后非 OO 普通输出时保留剩余字节
	OnFrame          func(dir StreamDirection, h Header) error
	OnZFile          func(info ZFileInfo) error
	OnData           func(offset int64, decodedLen int) error
	OnOO             func()
	OnNonOOAfterZFIN func()
	CanExpectOO      func() bool
}

// ObservedFile 返回已通过安全校验的唯一 ZFILE 元数据。
func (f *StreamFilter) ObservedFile() ZFileInfo { return f.observedFile }

// Remaining 返回终帧之后保留在缓冲中的未消费普通字节（如紧邻的终端提示符）。
func (f *StreamFilter) Remaining() []byte {
	if len(f.buf) == 0 {
		return nil
	}
	return append([]byte(nil), f.buf...)
}

// NewStreamFilter 创建指定方向的 ZMODEM 协议安全过滤器。
func NewStreamFilter(dir StreamDirection, cfg FilterConfig) *StreamFilter {
	return &StreamFilter{dir: dir, cfg: cfg, mode: modeSeekHeader}
}

// Feed 输入一批原始线路字节，返回已通过安全与 CRC 校验、允许转发给对端的字节切片。
func (f *StreamFilter) Feed(chunk []byte) ([]byte, error) {
	if len(chunk) > 0 {
		f.buf = append(f.buf, chunk...)
	}
	var out []byte
	for len(f.buf) > 0 {
		if f.mode == modeSeekHeader {
			// 检测 5 个连续 CAN (0x18) 取消序列。
			if canIdx := bytes.Index(f.buf, []byte{ZDLE, ZDLE, ZDLE, ZDLE, ZDLE}); canIdx >= 0 {
				padIdx := bytes.IndexByte(f.buf[:canIdx], ZPAD)
				if padIdx < 0 {
					f.buf = nil
					return out, ErrPeerCancelled
				}
			}

			// 在双方交换 ZFIN 后，允许发送方末尾的 "OO" 结束确认字节（跳过可能跨包到达的 ZHEX 帧尾 \r/\n/XON）。
			if f.dir == DirSenderToReceiver && f.CanExpectOO != nil && f.CanExpectOO() {
				trimmed := bytes.TrimLeft(f.buf, "\r\n\x8a\x11\x13")
				if len(trimmed) != len(f.buf) {
					f.buf = trimmed
				}
				if bytes.HasPrefix(f.buf, []byte("OO")) {
					out = append(out, 'O', 'O')
					f.buf = f.buf[2:]
					if f.OnOO != nil {
						f.OnOO()
					}
					if f.StopAfterOO {
						return out, nil
					}
					continue
				}
				if len(f.buf) == 1 && f.buf[0] == 'O' {
					return out, nil
				}
				if len(f.buf) > 0 && f.StopAfterOO && f.buf[0] != 'O' && f.buf[0] != ZPAD && f.buf[0] != ZDLE {
					// 免接入发送端在部分平台 PTY 退出时可能丢失 "OO" 并紧随打印提示符；保留原样提示符不吞掉。
					if f.OnNonOOAfterZFIN != nil {
						f.OnNonOOAfterZFIN()
					}
					return out, nil
				}
			}

			padIdx := bytes.IndexByte(f.buf, ZPAD)
			if padIdx < 0 {
				keep := tailKeepNoPad(f.buf)
				if len(f.buf)-keep > maxNoiseBuffer {
					return out, errors.New("协议流中出现过长非帧数据")
				}
				if keep > 0 {
					f.buf = append(f.buf[:0], f.buf[len(f.buf)-keep:]...)
				} else {
					f.buf = f.buf[:0]
				}
				return out, nil
			}
			if padIdx > maxNoiseBuffer {
				return out, errors.New("帧头前导数据超过允许上限")
			}
			if padIdx > 0 {
				f.buf = f.buf[padIdx:]
			}

			hdr, consumed, needMore, err := parseHeader(f.buf)
			if needMore {
				return out, nil
			}
			if err != nil {
				return out, err
			}
			f.buf = f.buf[consumed:]

			if err := f.validateHeaderAllowed(hdr); err != nil {
				return out, err
			}
			if f.OnFrame != nil {
				if err := f.OnFrame(f.dir, hdr); err != nil {
					return out, err
				}
			}

			switch hdr.Type {
			case ZFILE:
				f.zfileCount++
				if f.zfileCount > 1 {
					return out, errors.New("安全策略拒绝多文件传输（检测到第二个 ZFILE 帧）")
				}
				f.mode = modeSubpacket
				f.curHeader = hdr
				f.useCRC32 = hdr.Encoding == ZBIN32
				f.pendingRaw = append([]byte(nil), hdr.Raw...)
			case ZSINIT:
				f.mode = modeSubpacket
				f.curHeader = hdr
				f.useCRC32 = hdr.Encoding == ZBIN32
				f.pendingRaw = append([]byte(nil), hdr.Raw...)
			case ZDATA:
				if !f.verifiedFile {
					return out, errors.New("未收到已核验的唯一 ZFILE 文件头，拒绝 ZDATA 帧")
				}
				startPos := int64(hdr.Position())
				if err := f.checkOffset(startPos, "ZDATA"); err != nil {
					return out, err
				}
				out = append(out, hdr.Raw...)
				f.mode = modeSubpacket
				f.curHeader = hdr
				f.dataOffset = startPos
				f.useCRC32 = hdr.Encoding == ZBIN32
				f.pendingRaw = nil
			case ZEOF:
				if !f.verifiedFile {
					return out, errors.New("未收到已核验的唯一 ZFILE 文件头，拒绝 ZEOF 帧")
				}
				eofPos := int64(hdr.Position())
				if exp := f.effectiveExpectedSize(); exp >= 0 && eofPos != exp {
					return out, fmt.Errorf("ZEOF 长度 %d 与源文件长度 %d 不符", eofPos, exp)
				}
				out = append(out, hdr.Raw...)
			case ZFIN:
				out = append(out, hdr.Raw...)
				if f.StopAfterZFIN {
					return out, nil
				}
			default:
				out = append(out, hdr.Raw...)
			}
			continue
		}

		// modeSubpacket: 先校验 CRC 与边界，再放行子包。
		if len(f.buf) > maxSubpacketRaw {
			return out, errors.New("ZMODEM 数据子包超过允许长度上限")
		}
		payload, rawSub, frameEnd, consumed, needMore, err := parseSubpacket(f.buf, f.useCRC32)
		if needMore {
			return out, nil
		}
		if err != nil {
			return out, err
		}
		f.buf = f.buf[consumed:]

		switch f.curHeader.Type {
		case ZFILE:
			info, err := ParseZFilePayload(payload)
			if err != nil {
				return out, err
			}
			if err := f.validateZFile(info); err != nil {
				return out, err
			}
			if f.OnZFile != nil {
				if err := f.OnZFile(info); err != nil {
					return out, err
				}
			}
			f.verifiedFile = true
			f.observedFile = info
			out = append(out, f.pendingRaw...)
			out = append(out, rawSub...)
			f.pendingRaw = nil
			f.mode = modeSeekHeader

		case ZSINIT:
			if len(payload) > 32 {
				return out, errors.New("ZSINIT 参数过长，拒绝转发")
			}
			out = append(out, f.pendingRaw...)
			out = append(out, rawSub...)
			f.pendingRaw = nil
			f.mode = modeSeekHeader

		case ZDATA:
			nextOffset := f.dataOffset + int64(len(payload))
			if err := f.checkOffset(nextOffset, "ZDATA 子包"); err != nil {
				return out, err
			}
			if f.OnData != nil {
				if err := f.OnData(f.dataOffset, len(payload)); err != nil {
					return out, err
				}
			}
			f.dataOffset = nextOffset
			out = append(out, rawSub...)
			if frameEnd == ZCRCE || frameEnd == ZCRCW {
				f.mode = modeSeekHeader
			}
		}
	}
	return out, nil
}

func (f *StreamFilter) effectiveExpectedSize() int64 {
	if f.cfg.ExpectedSize >= 0 {
		return f.cfg.ExpectedSize
	}
	if f.verifiedFile && f.observedFile.HasSize {
		return f.observedFile.Size
	}
	return -1
}

func (f *StreamFilter) checkOffset(offset int64, label string) error {
	if offset < 0 {
		return fmt.Errorf("%s 偏移非法: %d", label, offset)
	}
	if exp := f.effectiveExpectedSize(); exp >= 0 && offset > exp {
		return fmt.Errorf("%s 偏移 %d 超过源文件长度 %d", label, offset, exp)
	}
	if f.cfg.MaxFileSize > 0 && offset > f.cfg.MaxFileSize {
		return fmt.Errorf("%s 偏移 %d 超过工具支持上限 %d", label, offset, f.cfg.MaxFileSize)
	}
	return nil
}

func (f *StreamFilter) validateHeaderAllowed(h Header) error {
	switch h.Type {
	case ZCOMMAND:
		return errors.New("安全策略拒绝 ZCOMMAND 命令执行帧")
	case ZSTDERR:
		return errors.New("安全策略拒绝 ZSTDERR 帧")
	case ZFREECNT:
		return errors.New("安全策略拒绝未协商的 ZFREECNT 帧")
	case ZCHALLENGE:
		return errors.New("安全策略拒绝未协商的 ZCHALLENGE 帧")
	}

	if f.dir == DirSenderToReceiver {
		switch h.Type {
		case ZRQINIT, ZSINIT, ZFILE, ZDATA, ZEOF, ZFIN, ZABORT, ZCAN, ZNAK, ZFERR:
			return nil
		default:
			return fmt.Errorf("发送方向拒绝未授权的 ZMODEM 帧类型 %d", h.Type)
		}
	}
	switch h.Type {
	case ZRINIT, ZACK, ZSKIP, ZNAK, ZABORT, ZFIN, ZFERR, ZCAN, ZCRC:
		return nil
	case ZRPOS:
		return f.checkOffset(int64(h.Position()), "ZRPOS")
	default:
		return fmt.Errorf("接收方向拒绝未授权的 ZMODEM 帧类型 %d", h.Type)
	}
}

func (f *StreamFilter) validateZFile(info ZFileInfo) error {
	if f.cfg.ExpectedFilename != "" {
		if info.Name != f.cfg.ExpectedFilename {
			return fmt.Errorf("拒绝与约定不符的传输文件名: 收到 %q，期望 %q", info.Name, f.cfg.ExpectedFilename)
		}
	} else if !f.cfg.AllowProtocolFilename {
		return errors.New("未配置预期文件名且未启用协议文件名模式")
	}
	if info.HasSize {
		if f.cfg.MaxFileSize > 0 && info.Size > f.cfg.MaxFileSize {
			return fmt.Errorf("文件大小 %d 超出工具支持上限 %d", info.Size, f.cfg.MaxFileSize)
		}
		if f.cfg.ExpectedSize >= 0 && info.Size != f.cfg.ExpectedSize {
			return fmt.Errorf("ZFILE 声明长度 %d 与源文件长度 %d 不符", info.Size, f.cfg.ExpectedSize)
		}
	}
	return nil
}

func tailKeepNoPad(b []byte) int {
	cans := 0
	for i := len(b) - 1; i >= 0 && b[i] == ZDLE && cans < 4; i-- {
		cans++
	}
	if cans > 0 {
		return cans
	}
	if len(b) > 0 && b[len(b)-1] == 'O' {
		return 1
	}
	return 0
}

func parseHeader(buf []byte) (Header, int, bool, error) {
	if len(buf) == 0 || buf[0] != ZPAD {
		return Header{}, 0, false, errors.New("帧头未以 ZPAD 开头")
	}
	j := 0
	for j < len(buf) && buf[j] == ZPAD {
		j++
		if j > maxZPADRun {
			return Header{}, 0, false, errors.New("连续 ZPAD 数量超过允许上限")
		}
	}
	if j == len(buf) {
		return Header{}, 0, true, nil
	}
	if buf[j] != ZDLE {
		return Header{}, 0, false, fmt.Errorf("无效的 ZMODEM 帧头前导字节 0x%02x", buf[j])
	}
	if j+1 >= len(buf) {
		return Header{}, 0, true, nil
	}
	enc := buf[j+1]
	switch enc {
	case ZHEX:
		if j < 2 {
			return Header{}, 0, false, errors.New("ZHEX 帧头缺少双 ZPAD")
		}
		hexStart := j + 2
		if len(buf) < hexStart+14 {
			return Header{}, 0, true, nil
		}
		var raw [7]byte
		if _, err := hex.Decode(raw[:], buf[hexStart:hexStart+14]); err != nil {
			return Header{}, 0, false, fmt.Errorf("ZHEX 帧头编码错误: %w", err)
		}
		wantCRC := uint16(raw[5])<<8 | uint16(raw[6])
		if CRC16(raw[:5]) != wantCRC {
			return Header{}, 0, false, errors.New("ZHEX 帧头 CRC-16 校验失败")
		}
		end := hexStart + 14
		// ZHEX 帧头后须等待完整行结束符（CR+LF/0x8a 或 LF/0x8a）到达再放行，
		// 避免正好切在 14 位 hex 后时截断帧尾并将后续 CR/LF 当作噪音丢弃。
		if end >= len(buf) {
			return Header{}, 0, true, nil
		}
		switch buf[end] {
		case '\r':
			end++
			if end >= len(buf) {
				return Header{}, 0, true, nil
			}
			if buf[end] == '\n' || buf[end] == 0x8a {
				end++
			}
		case '\n', 0x8a:
			end++
		}
		// 非 ZFIN/ZACK 的 ZHEX 帧头通常会附带 XON (0x11)；若已到达则一并原样转发。
		if raw[0] != ZFIN && raw[0] != ZACK && end < len(buf) && buf[end] == 0x11 {
			end++
		}
		var data [4]byte
		copy(data[:], raw[1:5])
		return Header{
			Encoding: ZHEX,
			Type:     raw[0],
			Data:     data,
			Raw:      append([]byte(nil), buf[:end]...),
		}, end, false, nil

	case ZBIN:
		raw, consumed, needMore, err := decodeZDLEFixed(buf[j+2:], 7)
		if needMore || err != nil {
			return Header{}, 0, needMore, err
		}
		wantCRC := uint16(raw[5])<<8 | uint16(raw[6])
		if CRC16(raw[:5]) != wantCRC {
			return Header{}, 0, false, errors.New("ZBIN 帧头 CRC-16 校验失败")
		}
		end := j + 2 + consumed
		var data [4]byte
		copy(data[:], raw[1:5])
		return Header{
			Encoding: ZBIN,
			Type:     raw[0],
			Data:     data,
			Raw:      append([]byte(nil), buf[:end]...),
		}, end, false, nil

	case ZBIN32:
		raw, consumed, needMore, err := decodeZDLEFixed(buf[j+2:], 9)
		if needMore || err != nil {
			return Header{}, 0, needMore, err
		}
		wantCRC := binary.LittleEndian.Uint32(raw[5:9])
		if crc32.ChecksumIEEE(raw[:5]) != wantCRC {
			return Header{}, 0, false, errors.New("ZBIN32 帧头 CRC-32 校验失败")
		}
		end := j + 2 + consumed
		var data [4]byte
		copy(data[:], raw[1:5])
		return Header{
			Encoding: ZBIN32,
			Type:     raw[0],
			Data:     data,
			Raw:      append([]byte(nil), buf[:end]...),
		}, end, false, nil

	default:
		return Header{}, 0, false, fmt.Errorf("不支持的 ZMODEM 帧头编码 0x%02x", enc)
	}
}

func decodeZDLEFixed(src []byte, count int) ([]byte, int, bool, error) {
	out := make([]byte, 0, count)
	consumed := 0
	for i := 0; i < len(src) && len(out) < count; i++ {
		b := src[i]
		if b == 0x11 || b == 0x13 || b == 0x91 || b == 0x93 {
			consumed = i + 1
			continue
		}
		if b == ZDLE {
			if i+1 >= len(src) {
				return nil, 0, true, nil
			}
			i++
			c := src[i]
			switch {
			case c == ZRUB0:
				out = append(out, 0x7f)
			case c == ZRUB1:
				out = append(out, 0xff)
			case c&0x60 == 0x40:
				out = append(out, c^0x40)
			default:
				return nil, 0, false, fmt.Errorf("无效的 ZDLE 转义字节 0x%02x", c)
			}
		} else {
			out = append(out, b)
		}
		consumed = i + 1
	}
	if len(out) < count {
		return nil, 0, true, nil
	}
	return out, consumed, false, nil
}

func parseSubpacket(buf []byte, useCRC32 bool) (payload []byte, rawSub []byte, frameEnd byte, consumed int, needMore bool, err error) {
	payload = make([]byte, 0, min(len(buf), 1024))
	crcLen := 2
	if useCRC32 {
		crcLen = 4
	}
	for i := 0; i < len(buf); i++ {
		b := buf[i]
		if b == 0x11 || b == 0x13 || b == 0x91 || b == 0x93 {
			continue
		}
		if b != ZDLE {
			payload = append(payload, b)
			continue
		}
		if i+1 >= len(buf) {
			return nil, nil, 0, 0, true, nil
		}
		c := buf[i+1]
		switch c {
		case ZCRCE, ZCRCG, ZCRCQ, ZCRCW:
			crcBytes, crcConsumed, more, decErr := decodeZDLEFixed(buf[i+2:], crcLen)
			if more || decErr != nil {
				return nil, nil, 0, 0, more, decErr
			}
			end := i + 2 + crcConsumed
			if c == ZCRCW && end < len(buf) && buf[end] == 0x11 {
				end++
			}
			if useCRC32 {
				h := crc32.NewIEEE()
				_, _ = h.Write(payload)
				_, _ = h.Write([]byte{c})
				want := binary.LittleEndian.Uint32(crcBytes)
				if h.Sum32() != want {
					return nil, nil, 0, 0, false, errors.New("ZMODEM 数据子包 CRC-32 校验失败")
				}
			} else {
				check := make([]byte, len(payload)+1)
				copy(check, payload)
				check[len(payload)] = c
				want := uint16(crcBytes[0])<<8 | uint16(crcBytes[1])
				if CRC16(check) != want {
					return nil, nil, 0, 0, false, errors.New("ZMODEM 数据子包 CRC-16 校验失败")
				}
			}
			return payload, append([]byte(nil), buf[:end]...), c, end, false, nil
		case ZRUB0:
			payload = append(payload, 0x7f)
			i++
		case ZRUB1:
			payload = append(payload, 0xff)
			i++
		case ZDLE:
			if i+4 < len(buf) && buf[i+2] == ZDLE && buf[i+3] == ZDLE && buf[i+4] == ZDLE {
				return nil, nil, 0, 0, false, ErrPeerCancelled
			}
			if i+4 >= len(buf) {
				return nil, nil, 0, 0, true, nil
			}
			return nil, nil, 0, 0, false, errors.New("子包中出现非法 ZDLE 序列")
		default:
			if c&0x60 == 0x40 {
				payload = append(payload, c^0x40)
				i++
			} else {
				return nil, nil, 0, 0, false, fmt.Errorf("子包中出现无效 ZDLE 转义 0x%02x", c)
			}
		}
	}
	return nil, nil, 0, 0, true, nil
}
