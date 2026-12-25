//go:build e2e

package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"whos-typing/internal/control"
	"whos-typing/internal/shell"
	"whos-typing/internal/zmodem"
)

type e2eTrackedWorkspace struct {
	*workspace
	mu           sync.Mutex
	transferDone chan control.TransferResult
}

func (w *e2eTrackedWorkspace) watchNextTransfer() <-chan control.TransferResult {
	ch := make(chan control.TransferResult, 1)
	w.mu.Lock()
	w.transferDone = ch
	w.mu.Unlock()
	return ch
}

func (w *e2eTrackedWorkspace) TransferFile(ctx context.Context, req control.TransferRequest, emit func(control.TransferEvent) error) control.TransferResult {
	res := w.workspace.TransferFile(ctx, req, emit)
	w.mu.Lock()
	ch := w.transferDone
	w.transferDone = nil
	w.mu.Unlock()
	if ch != nil {
		ch <- res
	}
	return res
}

type loopbackSSHD struct {
	port    int
	cmd     *exec.Cmd
	waitCh  chan error
	keyPath string
	known   string
}

func startLoopbackSSHD(t *testing.T, rootDir, name string) *loopbackSSHD {
	t.Helper()
	sshdPath := "/usr/sbin/sshd"
	if _, err := os.Stat(sshdPath); err != nil {
		t.Skipf("缺少 %s，跳过回环 SSH 集成测试: %v", sshdPath, err)
	}
	dir := filepath.Join(rootDir, name)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	hostKey := filepath.Join(dir, "host_ed25519")
	userKey := filepath.Join(dir, "user_ed25519")
	for _, k := range []string{hostKey, userKey} {
		cmd := exec.Command("/usr/bin/ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", k)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("ssh-keygen 失败: %s %v", out, err)
		}
	}
	pubBytes, err := os.ReadFile(userKey + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	authKeys := filepath.Join(dir, "authorized_keys")
	if err := os.WriteFile(authKeys, pubBytes, 0600); err != nil {
		t.Fatal(err)
	}
	hostPub, err := os.ReadFile(hostKey + ".pub")
	if err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	knownHosts := filepath.Join(dir, "known_hosts")
	khLine := fmt.Sprintf("[127.0.0.1]:%d %s", port, strings.TrimSpace(string(hostPub)))
	if err := os.WriteFile(knownHosts, []byte(khLine+"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	pidFile := filepath.Join(dir, "sshd.pid")
	cfg := fmt.Sprintf(`Port %d
ListenAddress 127.0.0.1
HostKey %s
PidFile %s
AuthorizedKeysFile %s
StrictModes no
PasswordAuthentication no
KbdInteractiveAuthentication no
ChallengeResponseAuthentication no
UsePAM no
PermitRootLogin no
AllowAgentForwarding no
AllowTcpForwarding no
X11Forwarding no
PrintMotd no
PrintLastLog no
Subsystem sftp internal-sftp
`, port, hostKey, pidFile, authKeys)
	cfgPath := filepath.Join(dir, "sshd_config")
	if err := os.WriteFile(cfgPath, []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(sshdPath, "-D", "-e", "-f", cfgPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var logBuf bytes.Buffer
	cmd.Stdout = &logBuf
	cmd.Stderr = &logBuf
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动回环 sshd 失败: %v", err)
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()

	srv := &loopbackSSHD{port: port, cmd: cmd, waitCh: waitCh, keyPath: userKey, known: knownHosts}
	t.Cleanup(func() { srv.stop() })

	// 等待 sshd 监听端口就绪。
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 150*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return srv
		}
		select {
		case wErr := <-waitCh:
			t.Fatalf("回环 sshd 提前退出: %v 日志=%s", wErr, logBuf.String())
		default:
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("等待回环 sshd 就绪超时，日志=%s", logBuf.String())
	return nil
}

func (s *loopbackSSHD) stop() {
	if s == nil || s.cmd == nil || s.cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-s.cmd.Process.Pid, syscall.SIGTERM)
	select {
	case <-s.waitCh:
		return
	case <-time.After(1 * time.Second):
	}
	_ = syscall.Kill(-s.cmd.Process.Pid, syscall.SIGKILL)
	select {
	case <-s.waitCh:
	case <-time.After(1 * time.Second):
	}
}

func TestZmodemCLIE2EOverLoopbackSSH(t *testing.T) {
	if _, err := zmodem.FindLocalTool("sz"); err != nil {
		t.Skipf("缺少本机 sz: %v", err)
	}
	if _, err := zmodem.FindLocalTool("rz"); err != nil {
		t.Skipf("缺少本机 rz: %v", err)
	}
	curUser, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}

	// 使用短路径临时目录避免 macOS Unix socket 路径长度超限。
	rootDir, err := os.MkdirTemp("/tmp", "wt-zm-e2e-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(rootDir) })

	// 1. 构建真实 whos-typing-cli (-tags e2e)。
	cliBin := filepath.Join(rootDir, "whos-typing-cli")
	buildCtx, buildCancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer buildCancel()
	buildCmd := exec.CommandContext(buildCtx, "go", "build", "-tags=e2e", "-o", cliBin, "../../cmd/whos-typing-cli")
	buildCmd.Env = append(os.Environ(), "GOWORK=off")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("构建 e2e CLI 失败: %s %v", out, err)
	}

	// 2. 启动两套独立回环 SSH 服务。
	sshd1 := startLoopbackSSHD(t, rootDir, "sshd1")
	sshd2 := startLoopbackSSHD(t, rootDir, "sshd2")

	// 3. 启动隔离控制服务与工作区。
	ctlDir := filepath.Join(rootDir, "ctl")
	t.Setenv("WHOS_TYPING_TEST_DIR", ctlDir)
	t.Setenv("SHELL", "/bin/zsh")

	server, err := control.Listen()
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	var remotes []*realRemotePane
	var rmu sync.Mutex
	ws := newWorkspace(testIDs(t), func(id string, onExit func(int)) (*pane, error) {
		sh, err := shell.New(t.TempDir())
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithCancel(context.Background())
		rp := &realRemotePane{
			sh:       sh,
			sendCh:   make(chan []byte, 64),
			stopSend: make(chan struct{}),
			readDone: make(chan struct{}),
		}
		sh.SetSender(func(p []byte) {
			cp := append([]byte(nil), p...)
			select {
			case rp.sendCh <- cp:
			case <-rp.stopSend:
			}
		})
		go func() {
			for {
				select {
				case data := <-rp.sendCh:
					_, _ = sh.Write(data)
				case <-rp.stopSend:
					return
				}
			}
		}()
		go func() {
			defer close(rp.readDone)
			_, _ = io.Copy(lockedWriter{mu: &rp.mu, w: &rp.screen}, sh)
		}()
		p := &pane{id: id, ctx: ctx, cancel: cancel, view: &controlView{control: sh}, closeFn: rp.close}
		p.target = controller{Session: sh, pane: p}
		rp.pane = p
		rmu.Lock()
		remotes = append(remotes, rp)
		rmu.Unlock()
		return p, nil
	})
	defer ws.shutdown()
	trackedWS := &e2eTrackedWorkspace{workspace: ws}
	go server.Serve(trackedWS)

	created1, err := ws.NewTab(true)
	if err != nil {
		t.Fatal(err)
	}
	created2, err := ws.NewTab(false)
	if err != nil {
		t.Fatal(err)
	}
	s1, s2 := created1.SessionID, created2.SessionID

	runCLI := func(timeout time.Duration, args ...string) (string, string, int) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, cliBin, args...)
		cmd.Env = append(os.Environ(), "WHOS_TYPING_TEST_DIR="+ctlDir)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		code := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else {
				code = -1
			}
		}
		return stdout.String(), stderr.String(), code
	}

	// 将两个会话分别通过独立 ssh 连接到两套回环 sshd 并接入交互式 Bash。
	sshServers := []*loopbackSSHD{sshd1, sshd2}
	for i, rp := range remotes {
		// 等待外层 zsh 就绪。
		readyDeadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(readyDeadline) {
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			res := rp.sh.Execute(ctx, "true")
			cancel()
			if res.Output != nil {
				_ = res.Output.Close()
				_ = os.Remove(res.Output.Name())
			}
			if res.Err == nil && res.ExitCode == 0 {
				break
			}
			time.Sleep(30 * time.Millisecond)
		}
		_ = rp.sh.ReleaseControl()

		srv := sshServers[i]
		marker := fmt.Sprintf("WT_SSH_READY_%d", i+1)
		sshLauncher := filepath.Join(rootDir, fmt.Sprintf("ssh-connect-%d.sh", i+1))
		sshPidFile := filepath.Join(rootDir, fmt.Sprintf("ssh-%d.pid", i+1))
		sshScript := fmt.Sprintf(
			"#!/bin/sh\necho $$ > '%s'\nexec /usr/bin/ssh -tt -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=yes -o UserKnownHostsFile='%s' -i '%s' -p %d %s@127.0.0.1 \"export PATH='/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin'; export PS1='WT_SSH_%d> '; printf '%s\\n'; exec /bin/bash --noprofile --norc -i\"\n",
			sshPidFile, srv.known, srv.keyPath, srv.port, curUser.Username, i+1, marker,
		)
		if err := os.WriteFile(sshLauncher, []byte(sshScript), 0700); err != nil {
			t.Fatal(err)
		}
		if _, err := rp.sh.Write([]byte(sshLauncher + "\r")); err != nil {
			t.Fatal(err)
		}
		rp.waitScreen(t, marker, 10*time.Second)
		rp.waitScreen(t, fmt.Sprintf("WT_SSH_%d> ", i+1), 5*time.Second)

		// 走真实 attach 接入远端 Bash。
		scriptCh := make(chan string, 1)
		attachDone := make(chan error, 1)
		go func() {
			attachDone <- rp.sh.Attach(context.Background(), "bash", func(script string) error {
				scriptCh <- script
				return nil
			})
		}()
		select {
		case script := <-scriptCh:
			if _, err := rp.sh.Write([]byte(script + "\r")); err != nil {
				t.Fatal(err)
			}
		case err := <-attachDone:
			t.Fatalf("SSH 会话 %d 接入提前失败: %v", i+1, err)
		case <-time.After(5 * time.Second):
			t.Fatalf("SSH 会话 %d 接入命令生成超时", i+1)
		}
		select {
		case err := <-attachDone:
			if err != nil {
				t.Fatalf("SSH 会话 %d 接入失败: %v", i+1, err)
			}
		case <-time.After(8 * time.Second):
			t.Fatalf("SSH 会话 %d 接入等待超时", i+1)
		}
		rp.waitReady(t, 5*time.Second)
	}

	// 验证真实 CLI session list --json。
	listOut, listErr, listCode := runCLI(10*time.Second, "session", "list", "--json")
	if listCode != 0 || !strings.Contains(listOut, s1) || !strings.Contains(listOut, s2) {
		t.Fatalf("session list 异常: code=%d out=%q err=%q", listCode, listOut, listErr)
	}

	workDir := filepath.Join(rootDir, "files")
	localDir := filepath.Join(workDir, "local")
	r1Dir := filepath.Join(workDir, "r1")
	r2Dir := filepath.Join(workDir, "r2")
	for _, d := range []string{localDir, r1Dir, r2Dir} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	sample := all256BytesSample(48) // 12,288 bytes 含全部 0x00..0xFF
	wantSHA := sha256Hex(sample)
	localSrc := filepath.Join(localDir, "artifact.bin")
	if err := os.WriteFile(localSrc, sample, 0600); err != nil {
		t.Fatal(err)
	}
	r1Path := filepath.Join(r1Dir, "uploaded.bin")
	r2Path := filepath.Join(r2Dir, "copied.bin")
	localDst := filepath.Join(localDir, "downloaded.bin")

	// 4. 真实 CLI 上传（经回环 SSH #1）。
	upOut, upErr, upCode := runCLI(35*time.Second, "--session", s1, "--expect-host", hostname, "file", "upload", "--json", localSrc, r1Path)
	var upRes control.TransferResult
	if upCode != 0 || json.Unmarshal([]byte(upOut), &upRes) != nil || !upRes.OK() || upRes.TargetSHA256 != wantSHA {
		t.Fatalf("CLI 回环 SSH 上传失败: code=%d out=%q err=%q res=%+v", upCode, upOut, upErr, upRes)
	}
	if !strings.Contains(upErr, "传输计划") {
		t.Fatalf("上传 stderr 缺少传输计划: %q", upErr)
	}
	t.Logf("E2E Upload OK: bytes=%d sha256=%s publish=%s cleanup=%s", upRes.FileBytes, upRes.TargetSHA256, upRes.PublishStatus, upRes.CleanupStatus)

	// 5. 真实 CLI 跨会话内存复制（回环 SSH #1 -> 本机内存 -> 回环 SSH #2）。
	cpOut, cpErr, cpCode := runCLI(40*time.Second, "file", "copy", "--from", s1, r1Path, "--to", s2, r2Path, "--expect-from-host", hostname, "--expect-to-host", hostname, "--json")
	var cpRes control.TransferResult
	if cpCode != 0 || json.Unmarshal([]byte(cpOut), &cpRes) != nil || !cpRes.OK() || cpRes.TargetSHA256 != wantSHA || cpRes.Channel != "zmodem_memory_relay" {
		t.Fatalf("CLI 回环 SSH 跨会话复制失败: code=%d out=%q err=%q res=%+v", cpCode, cpOut, cpErr, cpRes)
	}
	t.Logf("E2E Copy OK: bytes=%d sha256=%s publish=%s cleanup=%s", cpRes.FileBytes, cpRes.TargetSHA256, cpRes.PublishStatus, cpRes.CleanupStatus)

	// 6. 真实 CLI 下载（经回环 SSH #2）。
	dlOut, dlErr, dlCode := runCLI(35*time.Second, "--session", s2, "--expect-host", hostname, "file", "download", "--json", r2Path, localDst)
	var dlRes control.TransferResult
	if dlCode != 0 || json.Unmarshal([]byte(dlOut), &dlRes) != nil || !dlRes.OK() || dlRes.TargetSHA256 != wantSHA {
		t.Fatalf("CLI 回环 SSH 下载失败: code=%d out=%q err=%q res=%+v", dlCode, dlOut, dlErr, dlRes)
	}
	gotLocal, err := os.ReadFile(localDst)
	if err != nil || sha256Hex(gotLocal) != wantSHA {
		t.Fatalf("本地落点文件校验失败: err=%v", err)
	}
	t.Logf("E2E Download OK: bytes=%d sha256=%s publish=%s cleanup=%s", dlRes.FileBytes, dlRes.TargetSHA256, dlRes.PublishStatus, dlRes.CleanupStatus)

	// 7. 三种方向完成后验证两端下一条普通 CLI 命令均正常执行。
	for _, sid := range []string{s1, s2} {
		out, errOut, code := runCLI(10*time.Second, "--session", sid, "printf 'SSH_AFTER_ZMODEM_OK'")
		if code != 0 || !strings.Contains(out, "SSH_AFTER_ZMODEM_OK") {
			t.Fatalf("会话 %s 传输后执行下一条命令失败: code=%d out=%q err=%q", sid, code, out, errOut)
		}
	}

	// 8. 事件驱动主动取消：监听 stderr 确认真正进入 [transferring] 阶段后再发 SIGINT，严格断言非零退出、单份 JSON、未发布及另一个会话可用。
	bigSrc := filepath.Join(localDir, "cancel-big.bin")
	if err := os.WriteFile(bigSrc, all256BytesSample(8192), 0600); err != nil { // 2 MiB
		t.Fatal(err)
	}
	cancelDst := filepath.Join(r1Dir, "cancel-never.bin")
	srvCancelDone := trackedWS.watchNextTransfer()
	cCtx, cCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cCancel()
	cCmd := exec.CommandContext(cCtx, cliBin, "--session", s1, "file", "upload", "--json", bigSrc, cancelDst)
	cCmd.Env = append(os.Environ(), "WHOS_TYPING_TEST_DIR="+ctlDir)
	var cOut bytes.Buffer
	cCmd.Stdout = &cOut
	stderrPipe, err := cCmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cCmd.Start(); err != nil {
		t.Fatal(err)
	}

	enteredTransferring := make(chan struct{}, 1)
	stderrDone := make(chan string, 1)
	go func() {
		var all strings.Builder
		sc := bufio.NewScanner(stderrPipe)
		for sc.Scan() {
			line := sc.Text()
			all.WriteString(line)
			all.WriteByte('\n')
			if strings.HasPrefix(line, "[transferring]") {
				select {
				case enteredTransferring <- struct{}{}:
				default:
				}
			}
		}
		stderrDone <- all.String()
	}()

	select {
	case <-enteredTransferring:
		if err := cCmd.Process.Signal(os.Interrupt); err != nil {
			t.Fatalf("向 CLI 发送 SIGINT 失败: %v", err)
		}
	case <-time.After(15 * time.Second):
		_ = cCmd.Process.Kill()
		_ = cCmd.Wait()
		t.Fatalf("未观察到 [transferring] 进度事件；stderr=%q", <-stderrDone)
	}

	waitErr := cCmd.Wait()
	stderrLog := <-stderrDone
	exitCode := 0
	if waitErr != nil {
		if ee, ok := waitErr.(*exec.ExitError); ok {
			exitCode = ee.ExitCode()
		} else {
			exitCode = -1
		}
	}
	if exitCode == 0 {
		t.Fatalf("transferring 期间主动取消必须返回非零退出码；stdout=%q stderr=%q", cOut.String(), stderrLog)
	}
	dec := json.NewDecoder(&cOut)
	var cancelRes control.TransferResult
	if err := dec.Decode(&cancelRes); err != nil || dec.More() {
		t.Fatalf("主动取消 stdout 必须为单份 JSON: err=%v out=%q stderr=%q", err, cOut.String(), stderrLog)
	}
	if cancelRes.Success || cancelRes.PublishStatus != control.PublishNotPublished {
		t.Fatalf("主动取消结果必须为未发布: res=%+v stderr=%q", cancelRes, stderrLog)
	}
	// 有界等待真实服务端 TransferFile 完成收尾与清理后再断言未发布。
	select {
	case srvRes := <-srvCancelDone:
		if srvRes.Success || srvRes.PublishStatus != control.PublishNotPublished {
			t.Fatalf("服务端收尾结果必须仍为未发布: srvRes=%+v", srvRes)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("主动取消后服务端 TransferFile 未在有界时间内完成收尾")
	}
	if _, err := os.Stat(cancelDst); err == nil {
		t.Fatalf("主动取消后服务端收尾仍不得发布目标文件: %s", cancelDst)
	}
	// 验证另一会话 s2 完全不受影响；对 s1 验证恢复就绪或明确的未就绪保护（不产生误发）。
	s2CheckOut, s2CheckErr, s2CheckCode := runCLI(10*time.Second, "--session", s2, "printf 'S2_AFTER_S1_CANCEL_OK'")
	if s2CheckCode != 0 || !strings.Contains(s2CheckOut, "S2_AFTER_S1_CANCEL_OK") {
		t.Fatalf("s1 主动取消后 s2 应保持可用: code=%d out=%q err=%q", s2CheckCode, s2CheckOut, s2CheckErr)
	}
	// 先读取诊断状态，再对 s1 至多发送一条命令，按实际状态机做确定性断言（无固定睡眠、无自动重发）：
	// - 若发命令前已确认就绪且无未知态，则单次命令必须干净成功；
	// - 若发命令前仍未就绪/存在未确认的已取消 rz，则单次命令要么明确被拒绝（stdout 为空且给出未就绪/未知保护），
	//   要么在两次调用间恰好收齐 WT-ZM-END+提示符后干净执行且随后诊断确认处于就绪态。
	beforeDiagOut, _, beforeDiagCode := runCLI(10*time.Second, "--session", s1, "session", "status", "--json")
	var beforeDiag control.Diagnostic
	if beforeDiagCode != 0 || json.Unmarshal([]byte(beforeDiagOut), &beforeDiag) != nil {
		t.Fatalf("查询 s1 取消后前置诊断失败: code=%d out=%q", beforeDiagCode, beforeDiagOut)
	}
	afterOut, afterErr, afterCode := runCLI(10*time.Second, "--session", s1, "printf 'S1_RECOVERED_OK'")
	if beforeDiag.Remote == "ready" && !beforeDiag.Unknown {
		if afterCode != 0 || !strings.Contains(afterOut, "S1_RECOVERED_OK") {
			t.Fatalf("s1 已确认就绪时单次命令必须成功: code=%d out=%q err=%q before=%+v", afterCode, afterOut, afterErr, beforeDiag)
		}
		t.Logf("s1 取消后已确认就绪并完成下一条命令")
	} else if afterCode == 0 {
		if !strings.Contains(afterOut, "S1_RECOVERED_OK") {
			t.Fatalf("s1 恢复后命令输出异常: out=%q before=%+v", afterOut, beforeDiag)
		}
		afterDiagOut, _, afterDiagCode := runCLI(10*time.Second, "--session", s1, "session", "status", "--json")
		var afterDiag control.Diagnostic
		if afterDiagCode != 0 || json.Unmarshal([]byte(afterDiagOut), &afterDiag) != nil || afterDiag.Remote != "ready" || afterDiag.Unknown {
			t.Fatalf("s1 单次命令成功后诊断必须处于已就绪状态: code=%d out=%q diag=%+v", afterDiagCode, afterDiagOut, afterDiag)
		}
		t.Logf("s1 在收齐结束提示符后干净恢复并完成下一条命令")
	} else {
		if afterOut != "" {
			t.Fatalf("s1 未就绪拒绝执行时 stdout 应为空: out=%q err=%q before=%+v", afterOut, afterErr, beforeDiag)
		}
		if !strings.Contains(afterErr, "未知") && !strings.Contains(afterErr, "尚未就绪") && !strings.Contains(afterErr, "文件传输") {
			t.Fatalf("s1 未就绪时应返回明确保护错误: err=%q before=%+v", afterErr, beforeDiag)
		}
		t.Logf("s1 取消后保持未就绪保护: before=%+v err=%q", beforeDiag, strings.TrimSpace(afterErr))
	}

	// 9. 验证在真正 [transferring] 主动传输中途强杀隔离回环 SSH 进程（无 WT-ZM-END）：
	// 必须借由外层本地 Shell 恢复标记立刻中止传输、触发 remoteDisconnected、不发布目标文件、
	// 不向本地外层提示符注入协议/取消字节，且另一会话 s2 完全不受影响。
	// 若 s1 刚经历过取消尚未回到就绪，先等事件到达使第 9 步能真实进入 [transferring]。
	waitReady := time.Now().Add(5 * time.Second)
	for time.Now().Before(waitReady) {
		d := remotes[0].sh.SessionDiagnostic()
		if d.Remote == "ready" && !d.Unknown {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	dropDst := filepath.Join(r1Dir, "drop-mid-transfer-never.bin")
	srvDropDone := trackedWS.watchNextTransfer()
	dCtx, dCancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer dCancel()
	dCmd := exec.CommandContext(dCtx, cliBin, "--session", s1, "file", "upload", "--json", bigSrc, dropDst)
	dCmd.Env = append(os.Environ(), "WHOS_TYPING_TEST_DIR="+ctlDir)
	var dOut bytes.Buffer
	dCmd.Stdout = &dOut
	dStderrPipe, err := dCmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := dCmd.Start(); err != nil {
		t.Fatal(err)
	}
	dropTransferring := make(chan struct{}, 1)
	dStderrDone := make(chan string, 1)
	go func() {
		var all strings.Builder
		sc := bufio.NewScanner(dStderrPipe)
		for sc.Scan() {
			line := sc.Text()
			all.WriteString(line)
			all.WriteByte('\n')
			if strings.HasPrefix(line, "[transferring]") {
				select {
				case dropTransferring <- struct{}{}:
				default:
				}
			}
		}
		dStderrDone <- all.String()
	}()

	pidRaw, err := os.ReadFile(filepath.Join(rootDir, "ssh-1.pid"))
	if err != nil {
		t.Fatalf("读取 ssh-1.pid 失败: %v", err)
	}
	var ssh1PID int
	if _, err := fmt.Sscanf(strings.TrimSpace(string(pidRaw)), "%d", &ssh1PID); err != nil || ssh1PID <= 0 {
		t.Fatalf("解析 ssh-1.pid 失败: %q", string(pidRaw))
	}

	select {
	case <-dropTransferring:
		// 真正进入 [transferring] 后直接强杀 ssh-1 进程与 sshd1，模拟无 WT-ZM-END 的连接中断。
		_ = syscall.Kill(ssh1PID, syscall.SIGKILL)
		sshd1.stop()
	case <-time.After(15 * time.Second):
		_ = dCmd.Process.Kill()
		_ = dCmd.Wait()
		t.Fatalf("断线测试未能进入 [transferring]；stderr=%q", <-dStderrDone)
	}

	dropStart := time.Now()
	dWaitErr := dCmd.Wait()
	dStderrLog := <-dStderrDone
	if dWaitErr == nil {
		t.Fatalf("传输中 SSH 断开必须非零退出；stdout=%q stderr=%q", dOut.String(), dStderrLog)
	}
	dDec := json.NewDecoder(&dOut)
	var dropRes control.TransferResult
	if err := dDec.Decode(&dropRes); err != nil || dDec.More() {
		t.Fatalf("传输中断线 stdout 必须为单份 JSON: err=%v out=%q stderr=%q", err, dOut.String(), dStderrLog)
	}
	if dropRes.Success || dropRes.PublishStatus != control.PublishNotPublished {
		t.Fatalf("传输中断线结果必须为未发布: res=%+v stderr=%q", dropRes, dStderrLog)
	}
	select {
	case srvRes := <-srvDropDone:
		if srvRes.Success || srvRes.PublishStatus != control.PublishNotPublished {
			t.Fatalf("服务端断线收尾必须仍为未发布: %+v", srvRes)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("传输中 SSH 断开后服务端未在有界时间内结束（可能仍在吞外层提示符）")
	}
	if elapsed := time.Since(dropStart); elapsed > 10*time.Second {
		t.Fatalf("传输中断线应借恢复标记快速结束，实际耗时 %v", elapsed)
	}
	if _, err := os.Stat(dropDst); err == nil {
		t.Fatalf("传输中断线不得发布目标文件: %s", dropDst)
	}
	// 验证外层 Shell 已及时检测到 remoteDisconnected (Remote == "none") 且能干净执行本地命令。
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if remotes[0].sh.SessionDiagnostic().Remote == "none" {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if diag := remotes[0].sh.SessionDiagnostic(); diag.Remote != "none" {
		t.Fatalf("传输中 SSH 断开后应识别外层提示符并回到 remote=none，实际: %+v", diag)
	}
	localOut, localErr, localCode := runCLI(10*time.Second, "--session", s1, "printf 'LOCAL_SHELL_INTACT_AFTER_SSH_DROP'")
	if localCode != 0 || !strings.Contains(localOut, "LOCAL_SHELL_INTACT_AFTER_SSH_DROP") {
		t.Fatalf("SSH 断线后本地外层 Shell 应完好可执行: code=%d out=%q err=%q", localCode, localOut, localErr)
	}
	_, disErr, disCode := runCLI(10*time.Second, "--session", s1, "file", "upload", "--json", localSrc, filepath.Join(r1Dir, "after-drop.bin"))
	if disCode == 0 {
		t.Fatal("SSH 断开后 s1 上传不应成功")
	}
	t.Logf("传输中 SSH 断线快速恢复且后续拒绝上传: exit=%d err=%q", disCode, strings.TrimSpace(disErr))
	s2Out, s2Err, s2Code := runCLI(10*time.Second, "--session", s2, "printf 'S2_STILL_ALIVE'")
	if s2Code != 0 || !strings.Contains(s2Out, "S2_STILL_ALIVE") {
		t.Fatalf("s1 传输中断线不应影响 s2: code=%d out=%q err=%q", s2Code, s2Out, s2Err)
	}
}
