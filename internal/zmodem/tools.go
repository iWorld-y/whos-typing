// 本文件负责在受信任路径探测本机 sz/rz 工具、校验大小边界并安全回收子进程。
package zmodem

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ToolInfo 描述探测到的 sz 或 rz 可执行文件及版本信息。
type ToolInfo struct {
	Kind    string // "sz" 或 "rz"
	Path    string
	Version string
	Major   int
	Minor   int
	Known   bool
}

var trustedToolDirs = []string{
	"/opt/homebrew/bin",
	"/usr/local/bin",
	"/usr/bin",
	"/bin",
}

var versionPattern = regexp.MustCompile(`(\d+)\.(\d+)(?:\.(\d+))?`)

// FindLocalTool 从 PATH 和受信任系统路径定位本机 sz/lsz 或 rz/lrz（兼顾 macOS GUI 与终端 PATH 差异）。
func FindLocalTool(kind string) (string, error) {
	var names []string
	switch kind {
	case "sz":
		names = []string{"sz", "lsz"}
	case "rz":
		names = []string{"rz", "lrz"}
	default:
		return "", fmt.Errorf("不支持的工具类型: %q", kind)
	}

	var dirs []string
	seen := make(map[string]bool)
	for _, d := range filepath.SplitList(os.Getenv("PATH")) {
		if d == "" || !filepath.IsAbs(d) {
			continue
		}
		clean := filepath.Clean(d)
		if !seen[clean] {
			seen[clean] = true
			dirs = append(dirs, clean)
		}
	}
	for _, d := range trustedToolDirs {
		if !seen[d] {
			seen[d] = true
			dirs = append(dirs, d)
		}
	}

	for _, name := range names {
		for _, dir := range dirs {
			dinfo, err := os.Stat(dir)
			if err != nil || !dinfo.IsDir() || dinfo.Mode()&0002 != 0 {
				continue
			}
			candidate := filepath.Join(dir, name)
			info, err := os.Stat(candidate)
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			mode := info.Mode()
			if mode&0111 == 0 {
				continue
			}
			if mode&0002 != 0 {
				continue
			}
			return candidate, nil
		}
	}
	return "", fmt.Errorf("本机未找到 %s 工具（已检查 PATH 及标准安装目录），请先安装 lrzsz", kind)
}

// ParseToolVersion 解析 lrzsz 版本字符串。
func ParseToolVersion(kind, raw string) ToolInfo {
	line := strings.TrimSpace(raw)
	if idx := strings.IndexByte(line, '\n'); idx >= 0 {
		line = strings.TrimSpace(line[:idx])
	}
	info := ToolInfo{Kind: kind, Version: line}
	if m := versionPattern.FindStringSubmatch(line); len(m) >= 3 {
		maj, err1 := strconv.Atoi(m[1])
		min, err2 := strconv.Atoi(m[2])
		if err1 == nil && err2 == nil {
			info.Major, info.Minor, info.Known = maj, min, true
		}
	}
	return info
}

// ProbeLocalTool 查找本机工具并在硬超时内探测版本。
func ProbeLocalTool(ctx context.Context, kind string) (ToolInfo, error) {
	path, err := FindLocalTool(kind)
	if err != nil {
		return ToolInfo{}, err
	}
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(probeCtx, path, "--version")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Start(); err != nil {
		return ToolInfo{}, fmt.Errorf("执行本机 %s --version 失败: %w", kind, err)
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	select {
	case <-waitCh:
	case <-probeCtx.Done():
		killProcessGroup(cmd.Process, 200*time.Millisecond, waitCh)
		return ToolInfo{}, fmt.Errorf("探测本机 %s 版本超时", kind)
	}
	info := ParseToolVersion(kind, out.String())
	info.Path = path
	return info, nil
}

// MaxSupportedFileSize 根据收发双方 lrzsz 版本计算已验证的文件偏移上限，拒绝可能截断的超大文件。
func MaxSupportedFileSize(sender, receiver ToolInfo) int64 {
	both13 := sender.Known && receiver.Known &&
		(sender.Major > 0 || sender.Minor >= 13) &&
		(receiver.Major > 0 || receiver.Minor >= 13)
	if both13 {
		return math.MaxUint32
	}
	return math.MaxInt32
}

// boundedBuffer 仅保留有限长度的诊断输出，绝不无限增长或混入协议流。
type boundedBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.buf.Len() < b.limit {
		avail := b.limit - b.buf.Len()
		if len(p) > avail {
			b.buf.Write(p[:avail])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(b.buf.String())
}

// LocalToolProcess 使用显式管理的 os.Pipe 托管本机 sz/rz 子进程，避免 StdoutPipe 与 cmd.Wait 竞态提前关闭读端。
type LocalToolProcess struct {
	cmd      *exec.Cmd
	stdinW   *os.File
	stdoutR  *os.File
	stderr   *boundedBuffer
	waitCh   chan error
	waitOnce sync.Once
	waitErr  error
	exitCode int
	done     chan struct{}
}

// StartLocalSZ 启动本机 sz 发送单个普通文件（按路径调用，避免标准输入占位长度）。
func StartLocalSZ(toolPath, filePath string) (*LocalToolProcess, error) {
	return startLocalProcess(toolPath, []string{"-b", "-e", "-q", "--", filePath}, "")
}

// StartLocalRZ 在独占的 0700 临时目录中以受限模式启动本机 rz。
func StartLocalRZ(toolPath, tempDir string) (*LocalToolProcess, error) {
	return startLocalProcess(toolPath, []string{"-b", "-e", "-q", "-R", "-t", "150"}, tempDir)
}

func startLocalProcess(toolPath string, args []string, workDir string) (*LocalToolProcess, error) {
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("创建工具输入管道失败: %w", err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		_ = inR.Close()
		_ = inW.Close()
		return nil, fmt.Errorf("创建工具输出管道失败: %w", err)
	}
	cmd := exec.Command(toolPath, args...)
	if workDir != "" {
		cmd.Dir = workDir
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdin = inR
	cmd.Stdout = outW
	errBuf := &boundedBuffer{limit: 8 << 10}
	cmd.Stderr = errBuf
	if err := cmd.Start(); err != nil {
		_ = inR.Close()
		_ = inW.Close()
		_ = outR.Close()
		_ = outW.Close()
		return nil, fmt.Errorf("启动本机工具 %s 失败: %w", filepath.Base(toolPath), err)
	}
	// 子进程继承后立即关闭父进程多余的管道端，保证 EOF 准确触发且 cmd.Wait 不影响父进程读完尾部字节。
	_ = inR.Close()
	_ = outW.Close()

	p := &LocalToolProcess{
		cmd:     cmd,
		stdinW:  inW,
		stdoutR: outR,
		stderr:  errBuf,
		waitCh:  make(chan error, 1),
		done:    make(chan struct{}),
	}
	go func() {
		err := cmd.Wait()
		p.waitCh <- err
		close(p.done)
	}()
	return p, nil
}

func (p *LocalToolProcess) Read(b []byte) (int, error)  { return p.stdoutR.Read(b) }
func (p *LocalToolProcess) Write(b []byte) (int, error) { return p.stdinW.Write(b) }
func (p *LocalToolProcess) CloseWrite() error           { return p.stdinW.Close() }
func (p *LocalToolProcess) StderrSummary() string       { return p.stderr.String() }

// Wait 在给定超时内等待子进程正常退出；超时后按 SIGTERM -> 短等待 -> SIGKILL 强行回收整个进程组。
func (p *LocalToolProcess) Wait(timeout time.Duration) (int, error) {
	p.waitOnce.Do(func() {
		_ = p.stdinW.Close()
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case err := <-p.waitCh:
			p.recordExit(err)
		case <-timer.C:
			_ = p.stdoutR.Close()
			killProcessGroup(p.cmd.Process, 400*time.Millisecond, p.waitCh)
			p.exitCode = -1
			p.waitErr = errors.New("本机传输工具退出超时，已强制终止回收")
		}
		_ = p.stdoutR.Close()
	})
	return p.exitCode, p.waitErr
}

// Terminate 立即停止工具并做有界进程组回收（绝不无界 waitpid）。
func (p *LocalToolProcess) Terminate() {
	p.waitOnce.Do(func() {
		_ = p.stdinW.Close()
		_ = p.stdoutR.Close()
		select {
		case err := <-p.waitCh:
			p.recordExit(err)
		default:
			killProcessGroup(p.cmd.Process, 400*time.Millisecond, p.waitCh)
			p.exitCode = -1
			p.waitErr = errors.New("本机传输工具已终止")
		}
	})
}

func (p *LocalToolProcess) recordExit(err error) {
	if err == nil {
		p.exitCode = 0
		p.waitErr = nil
		return
	}
	p.waitErr = err
	p.exitCode = 1
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		p.exitCode = exitErr.ExitCode()
		if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			p.exitCode = 128 + int(status.Signal())
		}
	}
}

func killProcessGroup(proc *os.Process, grace time.Duration, waitCh <-chan error) {
	if proc == nil || proc.Pid <= 0 {
		return
	}
	pgid := proc.Pid
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	select {
	case <-waitCh:
		return
	case <-time.After(grace):
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	select {
	case <-waitCh:
	case <-time.After(time.Second):
	}
}
