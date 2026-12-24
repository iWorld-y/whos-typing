// 本文件在控制服务内跨会话保存命令元数据，不持有命令文本、输出或窗格。
package control

import (
	"context"
	"crypto/rand"
	"fmt"
	"sync"
	"time"

	"whos-typing/internal/hostidentity"
)

const (
	commandHistoryLimit = 256
	defaultCommandWait  = 24 * time.Hour
)

// CommandInfo 是一次查询的快照。WaitTimeout 只描述本次等待。
type CommandInfo struct {
	CommandID       string `json:"command_id"`
	SessionID       string `json:"session_id"`
	State           string `json:"state"`
	WaitTimeout     bool   `json:"wait_timeout"`
	ElapsedMS       int64  `json:"elapsed_ms"`
	ExitCode        *int   `json:"exit_code"`
	Message         string `json:"message,omitempty"`
	SuggestedAction string `json:"suggested_action,omitempty"`
}

// CommandLog 的同一把锁保护记录和按结束顺序排列的历史。
type CommandLog struct {
	mu      sync.Mutex
	records map[string]*Command
	history []string
}

// Command 将 Shell 的完成通知关联到一次受理。旧调用不传记录。
type Command struct {
	log     *CommandLog
	info    CommandInfo
	started time.Time
	done    chan struct{}
}

// Start 创建一条运行记录，准入失败时由调用方移除。
func (l *CommandLog) Start(sessionID string) *Command {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.records == nil {
		l.records = make(map[string]*Command)
	}
	id := rand.Text()
	c := &Command{log: l, started: time.Now(), done: make(chan struct{}), info: CommandInfo{CommandID: id, SessionID: sessionID, State: "running"}}
	l.records[id] = c
	return c
}

func (l *CommandLog) lookup(id string) *Command {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.records[id]
}

// Completed 仅在收到匹配的完成通知后记录实际退出码。
func (c *Command) Completed(code int) { c.finish("completed", &code, "") }

// Interrupted 记录已确认未发送的取消。
func (c *Command) Interrupted(message string) { c.finish("interrupted", nil, message) }

// Unknown 记录无法再确认的结果，不推断 Shell 的退出码。
func (c *Command) Unknown(message string) { c.finish("unknown", nil, message) }

func (c *Command) finish(state string, code *int, message string) {
	if c == nil {
		return
	}
	l := c.log
	l.mu.Lock()
	defer l.mu.Unlock()
	if c.info.State != "running" {
		return
	}
	c.info.State, c.info.ExitCode, c.info.Message = state, code, message
	c.info.ElapsedMS = time.Since(c.started).Milliseconds()
	if state == "unknown" {
		c.info.SuggestedAction = "请人工核对结果，不要自动重试"
	}
	close(c.done)
	l.history = append(l.history, c.info.CommandID)
	if len(l.history) > commandHistoryLimit {
		delete(l.records, l.history[0])
		l.history = l.history[1:]
	}
}

// Status 返回独立快照，终态耗时固定在收到通知时。
func (c *Command) Status() CommandInfo {
	c.log.mu.Lock()
	defer c.log.mu.Unlock()
	info := c.info
	if info.State == "running" {
		info.ElapsedMS = time.Since(c.started).Milliseconds()
	}
	return info
}

func (i CommandInfo) actions() string {
	return fmt.Sprintf("whos-typing-cli command status %s 或 whos-typing-cli command wait %s", i.CommandID, i.CommandID)
}

func (i *CommandInfo) timeout() {
	i.WaitTimeout = true
	if i.State == "running" {
		i.Message = "本次等待超时，结果未知，命令可能仍在运行"
		i.SuggestedAction = i.actions()
	}
}

func (l *CommandLog) query(ctx context.Context, ws Workspace, req request) response {
	c := l.lookup(req.CommandID)
	if c == nil {
		return response{Error: "命令 ID 不存在或已失效"}
	}
	info := c.Status()
	_, _, err := ws.ResolveSession(info.SessionID)
	if req.Action == "command.wait" && info.State == "running" && err == nil {
		select {
		case <-c.done:
		case <-ctx.Done():
		}
		info = c.Status()
		_, _, err = ws.ResolveSession(info.SessionID)
	}
	if err != nil {
		c.Unknown("未收到完成通知，结果未知")
		info = c.Status()
		info.Message = "所属会话已关闭。" + info.Message
	}
	if ctx.Err() == context.DeadlineExceeded && info.State == "running" {
		info.timeout()
	}
	return response{Command: &info}
}

// WaitResult 只供原同步请求使用，负责交付或清理临时输出。
type WaitResult func(context.Context) Result

type commandStarter interface {
	StartCommand(string, *Command, bool) (WaitResult, error)
}

// submit 只为通过 Shell 准入的请求保留记录。调用 Shell 时不持有记录锁。
func (l *CommandLog) submit(starter commandStarter, req request) (*Command, WaitResult, error) {
	c := l.Start(req.SessionID)
	wait, err := starter.StartCommand(req.Command, c, req.Action == "command.submit")
	if err != nil {
		l.mu.Lock()
		delete(l.records, c.info.CommandID)
		l.mu.Unlock()
		return nil, nil, err
	}
	return c, wait, nil
}

// checkedCommandStarter 校验远端，且只在业务命令准入时登记记录。
type checkedCommandStarter interface {
	StartCheckedCommand(context.Context, string, string, bool, func() *Command) (WaitResult, error)
}

func (l *CommandLog) submitChecked(ctx context.Context, executor Executor, req request) (WaitResult, *Command, error) {
	if err := hostidentity.ValidateExpected(req.ExpectHost); err != nil {
		return nil, nil, err
	}
	starter, ok := executor.(checkedCommandStarter)
	if !ok {
		return nil, nil, hostidentity.Unknown("local").Check(req.ExpectHost)
	}
	var record *Command
	wait, err := starter.StartCheckedCommand(ctx, req.Command, req.ExpectHost, req.Action == "command.submit", func() *Command {
		record = l.Start(req.SessionID)
		return record
	})
	return wait, record, err
}
