// 本文件定义 ZMODEM 文件传输的控制协议类型、服务端路由和客户端调用。
package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"strings"
)

// 传输方向常量。
const (
	TransferUpload   = "upload"
	TransferDownload = "download"
	TransferCopy     = "copy"
)

// 发布状态常量。
const (
	PublishPublished    = "published"
	PublishSent         = "sent" // 免接入上传协议发送完成（未核验远端落盘路径与远端 SHA-256）
	PublishNotPublished = "not_published"
	PublishUnknown      = "unknown"
)

// 清理状态常量。
const (
	CleanupCleaned   = "cleaned"
	CleanupNotNeeded = "not_needed"
	CleanupFailed    = "failed"
	CleanupUnknown   = "unknown"
)

// TransferRequest 描述一次单文件 ZMODEM 传输请求。
type TransferRequest struct {
	Direction      string `json:"direction"`
	SessionID      string `json:"session_id,omitempty"`
	FromSessionID  string `json:"from_session_id,omitempty"`
	ToSessionID    string `json:"to_session_id,omitempty"`
	LocalPath      string `json:"local_path,omitempty"`
	RemotePath     string `json:"remote_path,omitempty"`
	SourcePath     string `json:"source_path,omitempty"`
	DestPath       string `json:"dest_path,omitempty"`
	ExpectHost     string `json:"expect_host,omitempty"`
	ExpectFromHost string `json:"expect_from_host,omitempty"`
	ExpectToHost   string `json:"expect_to_host,omitempty"`
	Overwrite      bool   `json:"overwrite,omitempty"`
}

// TransferEndpoint 描述传输的一端及其核验与路径信息。
type TransferEndpoint struct {
	Role        string   `json:"role"`
	SessionID   string   `json:"session_id,omitempty"`
	Path        string   `json:"path"`
	Hostname    string   `json:"hostname,omitempty"`
	IPs         []string `json:"ips,omitempty"`
	User        string   `json:"user,omitempty"`
	Tool        string   `json:"tool,omitempty"`
	Permissions string   `json:"permissions,omitempty"`
}

// TransferCleanup 记录本次传输的临时文件清理状态与核查信息。
type TransferCleanup struct {
	Status          string `json:"status"`
	Endpoint        string `json:"endpoint,omitempty"`
	TempPath        string `json:"temp_path,omitempty"`
	RequestID       string `json:"request_id,omitempty"`
	Message         string `json:"message,omitempty"`
	SuggestedAction string `json:"suggested_action,omitempty"`
}

// TransferEvent 是传输过程中向 CLI 或 UI 流式回报的进度与阶段事件。
type TransferEvent struct {
	Phase            string            `json:"phase"`
	RequestID        string            `json:"request_id,omitempty"`
	Direction        string            `json:"direction,omitempty"`
	Channel          string            `json:"channel,omitempty"`
	Relay            string            `json:"relay,omitempty"`
	Source           *TransferEndpoint `json:"source,omitempty"`
	Target           *TransferEndpoint `json:"target,omitempty"`
	TotalBytes       int64             `json:"total_bytes,omitempty"`
	TransferredBytes int64             `json:"transferred_bytes,omitempty"`
	Retransmits      int               `json:"retransmits,omitempty"`
	Message          string            `json:"message,omitempty"`
}

// TransferResult 是单次传输的最终结构化结果。
type TransferResult struct {
	RequestID       string           `json:"request_id,omitempty"`
	Direction       string           `json:"direction"`
	Channel         string           `json:"channel"`
	Relay           string           `json:"relay"`
	Phase           string           `json:"phase"`
	Success         bool             `json:"success"`
	Source          TransferEndpoint `json:"source"`
	Target          TransferEndpoint `json:"target"`
	FileBytes       int64            `json:"file_bytes"`
	SourceSHA256    string           `json:"source_sha256,omitempty"`
	TargetSHA256    string           `json:"target_sha256,omitempty"`
	PublishStatus   string           `json:"publish_status"`
	CleanupStatus   string           `json:"cleanup_status"`
	Cleanup         *TransferCleanup `json:"cleanup,omitempty"`
	FailedEndpoint  string           `json:"failed_endpoint,omitempty"`
	Reason          string           `json:"reason,omitempty"`
	Message         string           `json:"message,omitempty"`
	SuggestedAction string           `json:"suggested_action,omitempty"`
}

// OK 仅在确认发布且清理完成或无需清理时返回 true。
func (r TransferResult) OK() bool {
	return r.Success && r.PublishStatus == PublishPublished &&
		(r.CleanupStatus == CleanupCleaned || r.CleanupStatus == CleanupNotNeeded)
}

// AutoDismissEligible 报告该次传输终态是否符合 GUI 成功提示 10 秒自动关闭条件。
// 仅上传和下载适用；免接入上传按协议发送完成判定，已接入及免接入下载须确认发布，且均须清理正常或无需清理。
func (r TransferResult) AutoDismissEligible() bool {
	if r.Direction != TransferUpload && r.Direction != TransferDownload {
		return false
	}
	if !r.Success || (r.CleanupStatus != CleanupCleaned && r.CleanupStatus != CleanupNotNeeded) {
		return false
	}
	if r.Channel == "zmodem_direct" && r.Direction == TransferUpload {
		return r.PublishStatus == PublishSent
	}
	return r.PublishStatus == PublishPublished
}

type transferWorkspace interface {
	SupportsZmodemTransfer() bool
	TransferFile(ctx context.Context, req TransferRequest, emit func(TransferEvent) error) TransferResult
}

// ValidateRemotePath 校验远端绝对文件路径，拒绝控制字符、目录路径和路径穿越。
func ValidateRemotePath(p string) error {
	if p == "" {
		return errors.New("远端文件路径不能为空")
	}
	if !strings.HasPrefix(p, "/") {
		return fmt.Errorf("远端路径必须为绝对文件路径: %q", p)
	}
	if strings.HasSuffix(p, "/") {
		return fmt.Errorf("远端路径必须指向单个文件，不能以 / 结尾: %q", p)
	}
	if err := validatePathChars(p, "远端路径"); err != nil {
		return err
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." {
			return fmt.Errorf("远端路径不能包含相对段 %q: %q", seg, p)
		}
	}
	base := path.Base(p)
	if base == "" || base == "/" || base == "." || base == ".." {
		return fmt.Errorf("远端文件路径无效: %q", p)
	}
	return nil
}

// ValidateLocalPath 校验本地路径字符与基本格式。
func ValidateLocalPath(p string) error {
	if p == "" {
		return errors.New("本地文件路径不能为空")
	}
	if err := validatePathChars(p, "本地路径"); err != nil {
		return err
	}
	if strings.HasSuffix(p, string(filepath.Separator)) || strings.HasSuffix(p, "/") {
		return fmt.Errorf("本地路径必须指向单个文件，不能指向目录: %q", p)
	}
	base := filepath.Base(p)
	if base == "" || base == "." || base == ".." || base == string(filepath.Separator) {
		return fmt.Errorf("本地文件路径无效: %q", p)
	}
	return nil
}

func validatePathChars(p, label string) error {
	for i := 0; i < len(p); i++ {
		b := p[i]
		if b == 0 || b < 0x20 || b == 0x7f {
			return fmt.Errorf("%s不能包含 NUL 或控制字符", label)
		}
	}
	return nil
}

// ValidateTransferRequest 校验传输请求的必填字段与路径边界。
func ValidateTransferRequest(req TransferRequest) error {
	switch req.Direction {
	case TransferUpload, TransferDownload:
		if req.SessionID == "" {
			return errors.New("必须指定完整会话 ID")
		}
		if req.FromSessionID != "" || req.ToSessionID != "" || req.ExpectFromHost != "" || req.ExpectToHost != "" {
			return errors.New("单端传输不接受跨会话参数")
		}
		if err := ValidateLocalPath(req.LocalPath); err != nil {
			return err
		}
		if !filepath.IsAbs(req.LocalPath) {
			return fmt.Errorf("本地路径必须为绝对路径: %q", req.LocalPath)
		}
		if err := ValidateRemotePath(req.RemotePath); err != nil {
			return err
		}
	case TransferCopy:
		if req.FromSessionID == "" || req.ToSessionID == "" {
			return errors.New("跨会话复制必须同时指定源会话和目标会话 ID")
		}
		if req.FromSessionID == req.ToSessionID {
			return errors.New("跨会话复制的源会话和目标会话 ID 不能相同")
		}
		if req.SessionID != "" || req.ExpectHost != "" {
			return errors.New("跨会话复制应使用 --from/--to 和 --expect-from-host/--expect-to-host")
		}
		if err := ValidateRemotePath(req.SourcePath); err != nil {
			return fmt.Errorf("源%w", err)
		}
		if err := ValidateRemotePath(req.DestPath); err != nil {
			return fmt.Errorf("目标%w", err)
		}
	default:
		return fmt.Errorf("不支持的传输方向: %q", req.Direction)
	}
	return nil
}

func handleTransfer(ctx context.Context, out io.Writer, capability transferWorkspace, req *TransferRequest) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	write := json.NewEncoder(out).Encode
	if req == nil {
		_ = write(response{Error: "文件传输请求格式错误"})
		return
	}
	if err := ValidateTransferRequest(*req); err != nil {
		res := TransferResult{
			Direction:       req.Direction,
			Channel:         "zmodem",
			Phase:           "preflight",
			Success:         false,
			PublishStatus:   PublishNotPublished,
			CleanupStatus:   CleanupNotNeeded,
			Reason:          "invalid_request",
			Message:         err.Error(),
			SuggestedAction: "请检查会话 ID 和文件路径后重新发起传输",
		}
		_ = write(response{Phase: "done", TransferResult: &res})
		return
	}
	result := capability.TransferFile(ctx, *req, func(ev TransferEvent) error {
		if err := write(response{Phase: ev.Phase, TransferEvent: &ev}); err != nil {
			cancel()
			return err
		}
		return nil
	})
	if result.PublishStatus == "" {
		result.PublishStatus = PublishNotPublished
	}
	if result.CleanupStatus == "" {
		result.CleanupStatus = CleanupNotNeeded
	}
	_ = write(response{Phase: "done", TransferResult: &result})
}

// TransferFile 通过当前用户的本地控制 socket 发起 ZMODEM 文件传输。
func TransferFile(ctx context.Context, req TransferRequest, onEvent func(TransferEvent)) (TransferResult, error) {
	return transferFile(ctx, socketPath(directory()), req, onEvent)
}

func transferFile(ctx context.Context, path string, req TransferRequest, onEvent func(TransferEvent)) (TransferResult, error) {
	if err := ValidateTransferRequest(req); err != nil {
		return TransferResult{
			Direction:     req.Direction,
			Channel:       "zmodem",
			Phase:         "preflight",
			PublishStatus: PublishNotPublished,
			CleanupStatus: CleanupNotNeeded,
			Reason:        "invalid_request",
			Message:       err.Error(),
		}, err
	}
	c, err := connectWorkspace(path)
	if err != nil {
		return TransferResult{
			Direction:     req.Direction,
			Channel:       "zmodem",
			Phase:         "preflight",
			PublishStatus: PublishNotPublished,
			CleanupStatus: CleanupNotNeeded,
			Reason:        "connect_failed",
			Message:       err.Error(),
		}, err
	}
	defer c.conn.Close()
	if !c.zmodemTransfer {
		err := errors.New("当前窗口不支持 ZMODEM 文件传输，请升级 Who's Typing 窗口")
		return TransferResult{
			Direction:       req.Direction,
			Channel:         "zmodem",
			Phase:           "preflight",
			PublishStatus:   PublishNotPublished,
			CleanupStatus:   CleanupNotNeeded,
			Reason:          "unsupported_capability",
			Message:         err.Error(),
			SuggestedAction: "请升级 Who's Typing 窗口后再试",
		}, err
	}
	stop := context.AfterFunc(ctx, func() { _ = c.conn.Close() })
	defer stop()
	if err := c.send(request{Action: "file.transfer", Transfer: &req}); err != nil {
		return TransferResult{
			Direction:     req.Direction,
			Channel:       "zmodem",
			Phase:         "preflight",
			PublishStatus: PublishNotPublished,
			CleanupStatus: CleanupNotNeeded,
			Reason:        "send_failed",
			Message:       err.Error(),
		}, err
	}
	var lastPhase string
	var lastRequestID string
	var sawPublishing bool
	var lastSource, lastTarget TransferEndpoint
	var channel, relay string
	for {
		reply, err := c.reply()
		if err != nil {
			pub := PublishNotPublished
			cleanup := CleanupNotNeeded
			msg := fmt.Sprintf("终端连接已断开: %v", err)
			action := "请检查目标会话状态后再决定是否重新发起传输"
			if sawPublishing {
				pub = PublishUnknown
				cleanup = CleanupUnknown
				msg = "发布阶段连接中断，目标发布结果未知"
				action = "请人工核对目标文件内容与哈希，不要自动重试或删除目标文件"
			} else if lastPhase != "" {
				// preflight/plan 及之后均可能已创建私有临时目录，断线时清理状态必须报 unknown。
				cleanup = CleanupUnknown
				msg = fmt.Sprintf("传输在 %s 阶段中断，未进入发布阶段", lastPhase)
			}
			return TransferResult{
				RequestID:       lastRequestID,
				Direction:       req.Direction,
				Channel:         channel,
				Relay:           relay,
				Phase:           lastPhase,
				Success:         false,
				Source:          lastSource,
				Target:          lastTarget,
				PublishStatus:   pub,
				CleanupStatus:   cleanup,
				Reason:          "disconnected",
				Message:         msg,
				SuggestedAction: action,
			}, errors.New(msg)
		}
		if reply.Error != "" {
			return TransferResult{
				RequestID:     lastRequestID,
				Direction:     req.Direction,
				Channel:       channel,
				Relay:         relay,
				Phase:         lastPhase,
				Success:       false,
				Source:        lastSource,
				Target:        lastTarget,
				PublishStatus: PublishNotPublished,
				CleanupStatus: CleanupNotNeeded,
				Reason:        "protocol_error",
				Message:       reply.Error,
			}, errors.New(reply.Error)
		}
		if reply.Phase == "done" {
			if reply.TransferResult == nil {
				err := errors.New("文件传输响应格式错误")
				return TransferResult{
					Direction:     req.Direction,
					PublishStatus: PublishUnknown,
					CleanupStatus: CleanupUnknown,
					Reason:        "protocol_error",
					Message:       err.Error(),
				}, err
			}
			return *reply.TransferResult, nil
		}
		if reply.TransferEvent != nil {
			ev := *reply.TransferEvent
			lastPhase = ev.Phase
			if ev.RequestID != "" {
				lastRequestID = ev.RequestID
			}
			if ev.Channel != "" {
				channel = ev.Channel
			}
			if ev.Relay != "" {
				relay = ev.Relay
			}
			if ev.Source != nil {
				lastSource = *ev.Source
			}
			if ev.Target != nil {
				lastTarget = *ev.Target
			}
			if ev.Phase == "publishing" {
				sawPublishing = true
			}
			if onEvent != nil {
				onEvent(ev)
			}
			continue
		}
		err = errors.New("文件传输响应格式错误")
		return TransferResult{
			Direction:     req.Direction,
			PublishStatus: PublishUnknown,
			CleanupStatus: CleanupUnknown,
			Reason:        "protocol_error",
			Message:       err.Error(),
		}, err
	}
}
