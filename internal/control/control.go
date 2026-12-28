// Package control 提供仅供当前用户访问的本地命令入口。
package control

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"whos-typing/internal/hostidentity"
)

type request struct {
	ExpectHost string           `json:"expect_host,omitempty"`
	CommandID  string           `json:"command_id,omitempty"`
	Command    string           `json:"command"`
	Text       string           `json:"text,omitempty"`
	Action     string           `json:"action,omitempty"`
	Shell      string           `json:"shell,omitempty"`
	Timeout    int64            `json:"timeout,omitempty"`
	WaitStable int64            `json:"wait_stable,omitempty"`
	SessionID  string           `json:"session_id,omitempty"`
	TabID      string           `json:"tab_id,omitempty"`
	Title      string           `json:"title,omitempty"`
	Direction  string           `json:"direction,omitempty"`
	Focus      bool             `json:"focus,omitempty"`
	Target     string           `json:"target,omitempty"`
	Config     string           `json:"config,omitempty"`
	Transfer   *TransferRequest `json:"transfer,omitempty"`
}

type response struct {
	HostIdentity      bool              `json:"host_identity,omitempty"`
	CommandTracking   bool              `json:"command_tracking,omitempty"`
	Command           *CommandInfo      `json:"command,omitempty"`
	ExitCode          int               `json:"exit_code"`
	Error             string            `json:"error,omitempty"`
	Size              int64             `json:"size"`
	Phase             string            `json:"phase,omitempty"`
	Script            string            `json:"script,omitempty"`
	Control           string            `json:"control,omitempty"`
	Diagnostic        *Diagnostic       `json:"diagnostic,omitempty"`
	AttachDiagnostic  *AttachDiagnostic `json:"attach_diagnostic,omitempty"`
	AttachDiagnostics bool              `json:"attach_diagnostics,omitempty"`
	SessionID         string            `json:"session_id,omitempty"`
	Version           int               `json:"version,omitempty"`
	MultiSession      bool              `json:"multi_session,omitempty"`
	SessionPaste      bool              `json:"session_paste,omitempty"`
	ManagedSSH        bool              `json:"managed_ssh,omitempty"`
	ZmodemTransfer    bool              `json:"zmodem_transfer,omitempty"`
	List              *SessionList      `json:"list,omitempty"`
	Current           *CurrentSession   `json:"current,omitempty"`
	Created           *CreatedSession   `json:"created,omitempty"`
	TransferEvent     *TransferEvent    `json:"transfer_event,omitempty"`
	TransferResult    *TransferResult   `json:"transfer_result,omitempty"`
}

// Result 包含终端原始输出、退出码及无法完成时的错误。
type Result struct {
	Output   *os.File
	ExitCode int
	Err      error
}

// Executor 在图形窗口所持有的 Shell 中执行命令。
type Executor interface {
	Execute(context.Context, string) Result
}

// Attacher 等待用户在远端 Shell 手动完成接入。
type Attacher interface {
	Attach(context.Context, string, func(string) error) error
}

// AutoAttacher 等待用户在窗口确认后自动接入远端 Shell。
type AutoAttacher interface {
	AttachAuto(context.Context, string, func() error) error
}

// SessionReader 返回窗口当前显示及滚动历史中的文本。
type SessionReader interface {
	ReadSession() (string, error)
}

// ControlManager 读取和主动交还当前终端控制权。
type ControlManager interface {
	ControlStatus() string
	ReleaseControl() error
}

// Diagnostic 描述只读终端状态，Available 为 false 表示旧窗口未提供诊断。
type Diagnostic struct {
	SessionID       string                 `json:"session_id,omitempty"`
	Identity        *hostidentity.Identity `json:"identity,omitempty"`
	Note            string                 `json:"note"`
	Control         string                 `json:"control"`
	Remote          string                 `json:"remote"`
	RemoteInput     *RemoteInputDiagnostic `json:"remote_input,omitempty"`
	Unknown         bool                   `json:"unknown_result"`
	SuggestedAction string                 `json:"suggested_action"`
	Available       bool                   `json:"diagnostics_available"`
}

// RemoteInputDiagnostic 仅报告远端 Bash 输入计数与状态，不包含命令或输入内容。
type RemoteInputDiagnostic struct {
	Pending int  `json:"pending"`
	Dirty   bool `json:"dirty"`
	Orphan  bool `json:"orphan"`
}

type diagnosticProvider interface{ SessionDiagnostic() Diagnostic }

// managedWorkspace 提供显式创建受管 SSH 会话的能力；旧窗口不实现。
type managedWorkspace interface {
	OpenManagedSSH(target, config string, focus bool) (CreatedSession, error)
}

// Server 管理当前用户的 Unix socket 和相关连接。
type Server struct {
	commands CommandLog
	dir      string
	listener *net.UnixListener
	lock     *os.File
	wg       sync.WaitGroup
	mu       sync.Mutex
	conns    map[*net.UnixConn]struct{}
	serveEnd chan struct{}
}

func directory() string {
	if dir := testDirectory(); dir != "" {
		return dir
	}
	return filepath.Join("/tmp", "whos-typing-"+strconv.Itoa(os.Geteuid()))
}

func socketPath(dir string) string { return filepath.Join(dir, "control.sock") }

// Listen 创建私有目录并独占监听，避免覆盖另一个运行中的窗口。
func Listen() (*Server, error) {
	return listen(directory())
}

func listen(dir string) (*Server, error) {
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("创建本地通信目录失败: %w", err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || info.Mode().Perm() != 0700 || int(stat.Uid) != os.Geteuid() {
		return nil, fmt.Errorf("本地通信目录的所有者或权限不安全: %s", dir)
	}
	lock, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = lock.Close()
		return nil, errors.New("已有 Who's Typing 窗口运行")
	}
	path := socketPath(dir)
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			_ = lock.Close()
			return nil, fmt.Errorf("本地通信路径不是 socket: %s", path)
		}
		if err := os.Remove(path); err != nil {
			_ = lock.Close()
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		_ = lock.Close()
		return nil, err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		_ = lock.Close()
		return nil, fmt.Errorf("监听本地 socket 失败: %w", err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		_ = listener.Close()
		_ = lock.Close()
		return nil, err
	}
	return &Server{dir: dir, listener: listener, lock: lock, conns: make(map[*net.UnixConn]struct{}), serveEnd: make(chan struct{})}, nil
}

// Dir 返回仅当前用户可访问的运行目录。
func (s *Server) Dir() string { return s.dir }

// Serve 接收命令，直到监听关闭。
func (s *Server) Serve(executor Executor) {
	defer close(s.serveEnd)
	for {
		conn, err := s.listener.AcceptUnix()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.conns[conn] = struct{}{}
		s.mu.Unlock()
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer conn.Close()
			defer func() {
				s.mu.Lock()
				delete(s.conns, conn)
				s.mu.Unlock()
			}()
			s.handle(conn, executor)
		}()
	}
}

func (s *Server) handle(conn *net.UnixConn, executor Executor) {
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	r := bufio.NewReader(conn)
	line, err := r.ReadBytes('\n')
	if err != nil {
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	var req request
	if err := json.Unmarshal(line, &req); err != nil {
		_ = json.NewEncoder(conn).Encode(response{Error: "命令请求格式错误"})
		return
	}
	if executor == nil {
		_ = json.NewEncoder(conn).Encode(response{Error: "终端未启动"})
		return
	}
	workspace, hasWorkspace := executor.(Workspace)
	pasteCapability, _ := executor.(pasteWorkspace)
	managedCapability, _ := executor.(managedWorkspace)
	attachCapability, _ := executor.(attachDiagnosticsWorkspace)
	transferCapability, _ := executor.(transferWorkspace)
	zmodemTransfer := transferCapability != nil && transferCapability.SupportsZmodemTransfer()
	identityCapability, _ := executor.(interface{ SupportsHostIdentity() bool })
	hostIdentity := identityCapability != nil && identityCapability.SupportsHostIdentity()
	boundID := req.SessionID
	negotiated := req.Action == "hello"
	if negotiated {
		if !hasWorkspace {
			_ = json.NewEncoder(conn).Encode(response{Error: "窗口不支持多会话"})
			return
		}
		if err := json.NewEncoder(conn).Encode(response{Version: protocolVersion, MultiSession: true, CommandTracking: true, HostIdentity: hostIdentity, SessionPaste: pasteCapability != nil && pasteCapability.SupportsSessionPaste(), ManagedSSH: managedCapability != nil, AttachDiagnostics: attachCapability != nil && attachCapability.SupportsAttachDiagnostics(), ZmodemTransfer: zmodemTransfer}); err != nil {
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		line, err = r.ReadBytes('\n')
		_ = conn.SetReadDeadline(time.Time{})
		req = request{}
		if err != nil || json.Unmarshal(line, &req) != nil {
			_ = json.NewEncoder(conn).Encode(response{Error: "命令请求格式错误"})
			return
		}
	} else if req.SessionID != "" {
		_ = json.NewEncoder(conn).Encode(response{Error: "请先确认多会话协议"})
		return
	}
	if req.Action == "file.transfer" {
		if !negotiated || !zmodemTransfer {
			_ = json.NewEncoder(conn).Encode(response{Error: "当前窗口不支持 ZMODEM 文件传输，请升级 Who's Typing 窗口"})
			return
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			_, _ = io.Copy(io.Discard, r)
			cancel()
		}()
		handleTransfer(ctx, conn, transferCapability, req.Transfer)
		return
	}
	if req.Action == "session.paste" && (!negotiated || req.SessionID == "" || pasteCapability == nil || !pasteCapability.SupportsSessionPaste()) {
		_ = json.NewEncoder(conn).Encode(response{Error: "未发送粘贴：需要支持粘贴的窗口及完整会话 ID"})
		return
	}
	if req.Action == "ssh.open" {
		if !negotiated || managedCapability == nil {
			_ = json.NewEncoder(conn).Encode(response{Error: "当前窗口不支持受管 SSH 会话，请升级 Who's Typing 窗口"})
			return
		}
		reply := response{}
		created, err := managedCapability.OpenManagedSSH(req.Target, req.Config, req.Focus)
		if err != nil {
			reply.Error = err.Error()
		} else {
			reply.Created = &created
		}
		_ = json.NewEncoder(conn).Encode(reply)
		return
	}
	tracked := req.Action == "command.exec" || req.Action == "command.submit"
	query := req.Action == "command.wait" || req.Action == "command.status"
	if req.ExpectHost != "" && (!negotiated || !hostIdentity || !tracked) {
		_ = json.NewEncoder(conn).Encode(response{Error: "窗口不支持执行前主机校验，请升级 Who's Typing 窗口"})
		return
	}
	if tracked || query {
		if !negotiated || req.Timeout < 0 {
			_ = json.NewEncoder(conn).Encode(response{Error: "命令追踪请求格式错误"})
			return
		}
		if req.Timeout == 0 {
			req.Timeout = int64(defaultCommandWait)
		}
		_ = conn.SetDeadline(time.Now().Add(time.Duration(req.Timeout)).Add(10 * time.Second))
		if query {
			goto bound
		}
	}
	if hasWorkspace {
		reply := response{}
		switch req.Action {
		case "session.list":
			list, err := workspace.ListSessions()
			if err != nil {
				reply.Error = err.Error()
			} else {
				reply.List = &list
			}
		case "session.current":
			current, err := workspace.CurrentSession()
			if err != nil {
				reply.Error = err.Error()
			} else {
				reply.Current = &current
			}
		case "tab.rename":
			if err := workspace.RenameTab(req.TabID, req.Title); err != nil {
				reply.Error = err.Error()
			}
		case "tab.new":
			created, err := workspace.NewTab(req.Focus)
			if err != nil {
				reply.Error = err.Error()
			} else {
				reply.Created = &created
			}
		default:
			id, target, err := workspace.ResolveSession(req.SessionID)
			if err != nil {
				if isAttach(req.Action) {
					_ = json.NewEncoder(conn).Encode(attachReply("attached", req.SessionID, err))
					return
				}
				reply.Error = err.Error()
				if req.Action == "session.paste" {
					reply.Error = "未发送粘贴：" + reply.Error
				}
				_ = json.NewEncoder(conn).Encode(reply)
				return
			}
			switch req.Action {
			case "session.split":
				created, err := workspace.SplitSession(id, req.Direction, req.Focus)
				if err != nil {
					reply.Error = err.Error()
				} else {
					reply.Created = &created
				}
			case "session.focus":
				if err := workspace.FocusSession(id); err != nil {
					reply.Error = err.Error()
				}
			default:
				req.SessionID = id
				executor = target
				boundID = id
				goto bound
			}
		}
		_ = json.NewEncoder(conn).Encode(reply)
		return
	}
bound:
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_, _ = io.Copy(io.Discard, r)
		cancel()
	}()
	if req.Action == "session.paste" {
		handlePaste(ctx, conn, executor, req.Text)
		return
	}
	if req.Action == "session.read" {
		handleSessionRead(conn, executor)
		return
	}
	if req.Action == "session.status" || req.Action == "session.release" {
		manager, ok := executor.(ControlManager)
		if !ok {
			_ = json.NewEncoder(conn).Encode(response{Error: "终端不支持控制权管理"})
			return
		}
		reply := response{}
		if req.Action == "session.release" {
			if err := manager.ReleaseControl(); err != nil {
				reply.Error = err.Error()
			}
		} else {
			reply.Control = manager.ControlStatus()
			if provider, ok := executor.(diagnosticProvider); ok {
				d := provider.SessionDiagnostic()
				reply.Control = d.Control
				d.SessionID = boundID
				reply.Diagnostic = &d
			}
			if hostIdentity && reply.Diagnostic == nil {
				i := hostidentity.Unknown("local")
				reply.Diagnostic = &Diagnostic{SessionID: boundID, Control: reply.Control, Identity: &i}
			}
		}
		_ = json.NewEncoder(conn).Encode(reply)
		return
	}
	if isAttach(req.Action) {
		handleAttach(ctx, conn, req, executor, boundID)
		return
	}
	if (req.Action != "" && !tracked && !query) || req.Timeout < 0 {
		_ = json.NewEncoder(conn).Encode(response{Error: "命令请求格式错误"})
		return
	}
	if req.Timeout > 0 {
		var stop context.CancelFunc
		ctx, stop = context.WithTimeout(ctx, time.Duration(req.Timeout))
		defer stop()
	}
	if query {
		_ = json.NewEncoder(conn).Encode(s.commands.query(ctx, workspace, req))
		return
	}
	var result Result
	var record *Command
	starter, ok := executor.(commandStarter)
	if tracked && (ok || req.ExpectHost != "") {
		var wait WaitResult
		if req.ExpectHost != "" {
			wait, record, err = s.commands.submitChecked(ctx, executor, req)
		} else {
			record, wait, err = s.commands.submit(starter, req)
		}
		if err != nil {
			_ = json.NewEncoder(conn).Encode(response{Error: err.Error()})
			return
		}
		info := record.Status()
		if err := json.NewEncoder(conn).Encode(response{Phase: "accepted", Command: &info}); err != nil {
			cancel()
		}
		if req.Action == "command.submit" {
			return
		}
		result = wait(ctx)
	} else if req.Action == "command.submit" {
		_ = json.NewEncoder(conn).Encode(response{Error: "目标会话不支持异步执行"})
		return
	} else {
		result = executor.Execute(ctx, req.Command)
	}
	if result.Output != nil {
		defer os.Remove(result.Output.Name())
		defer result.Output.Close()
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return
	}
	reply := response{ExitCode: result.ExitCode}
	if result.Err != nil {
		reply.Error = result.Err.Error()
	}
	if record != nil {
		info := record.Status()
		if ctx.Err() == context.DeadlineExceeded && result.Err != nil {
			if info.State == "running" {
				info.timeout()
			}
			if info.State == "completed" {
				reply.Error = fmt.Sprintf("命令已完成，退出码 %d，未能返回完整执行结果", *info.ExitCode)
			} else if info.Message != "" {
				reply.Error = info.Message
			}
		}
		reply.Command = &info
	}
	if result.Output != nil {
		info, err := result.Output.Stat()
		if err != nil {
			reply.Error = err.Error()
		} else {
			reply.Size = info.Size()
		}
	}
	if err := json.NewEncoder(conn).Encode(reply); err != nil {
		return
	}
	if result.Output != nil {
		_, _ = io.CopyN(conn, result.Output, reply.Size)
	}
}

// Close 停止接收请求并等待现有请求结束。
func (s *Server) Close() error {
	err := s.listener.Close()
	<-s.serveEnd
	s.mu.Lock()
	for conn := range s.conns {
		_ = conn.Close()
	}
	s.mu.Unlock()
	s.wg.Wait()
	_ = syscall.Flock(int(s.lock.Fd()), syscall.LOCK_UN)
	return errors.Join(err, s.lock.Close())
}

// Run 将命令发送到已运行的 GUI，并把终端原始输出写入 out。
func Run(command string, out io.Writer) (int, error) {
	return run(socketPath(directory()), command, out)
}

// RunWithTimeout 设置执行时间上限；超时不代表远端命令已停止。
func RunWithTimeout(command string, timeout time.Duration, out io.Writer) (int, error) {
	return runTimed(socketPath(directory()), command, timeout, out)
}

func run(path, command string, out io.Writer) (int, error) {
	return runTimed(path, command, 0, out)
}

func runTimed(path, command string, timeout time.Duration, out io.Writer) (int, error) {
	conn, err := net.DialTimeout("unix", path, 2*time.Second)
	if err != nil {
		return 1, fmt.Errorf("无法连接 Who's Typing 窗口: %w", err)
	}
	defer conn.Close()
	if timeout > 0 {
		if err := conn.SetDeadline(time.Now().Add(timeout).Add(500 * time.Millisecond)); err != nil {
			return 1, err
		}
	}
	if err := json.NewEncoder(conn).Encode(request{Command: command, Timeout: int64(timeout)}); err != nil {
		if timeoutError(err) {
			return 1, errors.New("执行超时，结果未知，命令可能仍在执行")
		}
		return 1, fmt.Errorf("发送命令失败: %w", err)
	}
	r := bufio.NewReader(conn)
	line, err := r.ReadBytes('\n')
	if err != nil {
		if timeoutError(err) {
			return 1, errors.New("执行超时，结果未知，命令可能仍在执行")
		}
		return 1, fmt.Errorf("终端连接已断开: %w", err)
	}
	var reply response
	if err := json.Unmarshal(line, &reply); err != nil || reply.Size < 0 {
		return 1, errors.New("终端响应格式错误")
	}
	if _, err := io.CopyN(out, r, reply.Size); err != nil {
		if timeoutError(err) {
			return 1, errors.New("执行超时，结果未知，命令可能仍在执行")
		}
		return 1, fmt.Errorf("读取命令输出失败: %w", err)
	}
	if reply.Error != "" {
		return 1, errors.New(reply.Error)
	}
	return reply.ExitCode, nil
}

func timeoutError(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// SessionStatus 输出当前终端控制方。
func SessionStatus(out io.Writer) error {
	return sessionStatus(socketPath(directory()), out)
}

func sessionStatus(path string, out io.Writer) error {
	reply, err := sessionControl(path, "session.status")
	if err != nil {
		return err
	}
	switch reply.Control {
	case "human", "agent", "human_takeover":
		_, err = fmt.Fprintln(out, reply.Control)
		return err
	default:
		return errors.New("终端控制权响应格式错误")
	}
}

// ReleaseSession 主动交还 Agent 对终端的控制权。
func ReleaseSession() error {
	return sessionRelease(socketPath(directory()))
}

func sessionRelease(path string) error {
	_, err := sessionControl(path, "session.release")
	return err
}

func sessionControl(path, action string) (response, error) {
	conn, err := net.DialTimeout("unix", path, 2*time.Second)
	if err != nil {
		return response{}, fmt.Errorf("无法连接 Who's Typing 窗口: %w", err)
	}
	defer conn.Close()
	if err := json.NewEncoder(conn).Encode(request{Action: action}); err != nil {
		return response{}, fmt.Errorf("发送控制权请求失败: %w", err)
	}
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		return response{}, fmt.Errorf("终端连接已断开: %w", err)
	}
	var reply response
	if err := json.Unmarshal(line, &reply); err != nil {
		return response{}, errors.New("终端响应格式错误")
	}
	if reply.Error != "" {
		return response{}, errors.New(reply.Error)
	}
	return reply, nil
}

// AttachRemote 显示一次性接入命令并等待用户在远端执行。
func AttachRemote(shellName string, out io.Writer) error {
	return attachRemote(socketPath(directory()), shellName, out)
}

func attachRemote(path, shellName string, out io.Writer) error {
	return attachRemoteAction(path, shellName, "attach", out)
}

// AttachRemoteAuto 等待用户在窗口确认，并由窗口自动输入接入命令。
func AttachRemoteAuto(shellName string, out io.Writer) error {
	return attachRemoteAuto(socketPath(directory()), shellName, out)
}

func attachRemoteAuto(path, shellName string, out io.Writer) error {
	return attachRemoteAction(path, shellName, "attach.auto", out)
}

func attachRemoteAction(path, shellName, action string, out io.Writer) error {
	conn, err := net.DialTimeout("unix", path, 2*time.Second)
	if err != nil {
		return fmt.Errorf("无法连接 Who's Typing 窗口: %w", err)
	}
	defer conn.Close()
	if err := json.NewEncoder(conn).Encode(request{Action: action, Shell: shellName}); err != nil {
		return fmt.Errorf("发送接入请求失败: %w", err)
	}
	r := bufio.NewReader(conn)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return fmt.Errorf("终端连接已断开: %w", err)
		}
		var reply response
		if err := json.Unmarshal(line, &reply); err != nil {
			return errors.New("终端响应格式错误")
		}
		if reply.Error != "" {
			if action == "attach.auto" && reply.Error == "命令请求格式错误" {
				return errors.New("当前 Who's Typing 窗口不支持自动接入，请使用相同版本的窗口和 CLI")
			}
			return errors.New(reply.Error)
		}
		switch reply.Phase {
		case "instructions":
			if action != "attach" {
				return errors.New("终端不支持自动接入")
			}
			if _, err := fmt.Fprintf(out, "请在 GUI 的远端 Bash 空提示符粘贴并执行以下一行：\n%s\n等待接入，按 Ctrl+C 可取消。\n", reply.Script); err != nil {
				return err
			}
		case "confirmation":
			if action != "attach.auto" {
				return errors.New("终端响应格式错误")
			}
			if _, err := fmt.Fprintln(out, "请在 Who's Typing 窗口确认当前为目标服务器的远端 Bash 空提示符。\n等待确认和接入，按 Ctrl+C 可取消。"); err != nil {
				return err
			}
		case "attached":
			_, err := fmt.Fprintln(out, "远端 Bash 已接入。")
			return err
		default:
			return errors.New("终端响应格式错误")
		}
	}
}
