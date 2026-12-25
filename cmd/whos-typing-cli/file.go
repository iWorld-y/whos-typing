// 本文件解析并执行 file upload / download / copy 子命令，格式化进度与终态输出。
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"whos-typing/internal/control"
	"whos-typing/internal/hostidentity"
)

var (
	cliGetwd        = os.Getwd
	cliTransferFile = control.TransferFile
)

// parseFileArgs 解析 file upload / download / copy 的参数与路径约束。
func parseFileArgs(o *options, args []string, sessionSet bool) error {
	if len(args) == 0 {
		return errors.New("用法: file {upload|download|copy} ...")
	}
	sub := args[0]
	args = args[1:]
	switch sub {
	case "upload", "download":
		if !sessionSet || o.session == "" {
			return errors.New("文件上传和下载必须使用 --session 指定完整会话 ID")
		}
		o.action = "file." + sub
		var positional []string
		for len(args) > 0 {
			switch args[0] {
			case "--overwrite":
				if o.overwrite {
					return errors.New("--overwrite 不能重复")
				}
				o.overwrite, args = true, args[1:]
			case "--json":
				if o.json {
					return errors.New("--json 不能重复")
				}
				o.json, args = true, args[1:]
			case "--expect-host":
				if o.expectHost != "" || len(args) < 2 {
					return errors.New("--expect-host 仅可指定一次，且需要主机名或 IP")
				}
				if err := hostidentity.ValidateExpected(args[1]); err != nil {
					return err
				}
				o.expectHost, args = args[1], args[2:]
			default:
				if strings.HasPrefix(args[0], "--") {
					return fmt.Errorf("未知选项: %s", args[0])
				}
				positional = append(positional, args[0])
				args = args[1:]
			}
		}
		if len(positional) != 2 {
			if sub == "upload" {
				return errors.New("用法: whos-typing-cli --session ID [--expect-host HOST] file upload [--overwrite] [--json] LOCAL REMOTE")
			}
			return errors.New("用法: whos-typing-cli --session ID [--expect-host HOST] file download [--overwrite] [--json] REMOTE LOCAL")
		}
		var localRaw, remoteRaw string
		if sub == "upload" {
			localRaw, remoteRaw = positional[0], positional[1]
		} else {
			remoteRaw, localRaw = positional[0], positional[1]
		}
		if err := control.ValidateLocalPath(localRaw); err != nil {
			return err
		}
		localAbs, err := resolveLocalPath(localRaw)
		if err != nil {
			return err
		}
		if err := control.ValidateRemotePath(remoteRaw); err != nil {
			return err
		}
		o.transfer = control.TransferRequest{
			Direction:  sub,
			SessionID:  o.session,
			LocalPath:  localAbs,
			RemotePath: remoteRaw,
			ExpectHost: o.expectHost,
			Overwrite:  o.overwrite,
		}
		return control.ValidateTransferRequest(o.transfer)

	case "copy":
		if sessionSet || o.session != "" {
			return errors.New("file copy 不接受 --session，请使用 --from ID SOURCE --to ID DEST")
		}
		if o.expectHost != "" {
			return errors.New("file copy 不接受 --expect-host，请使用 --expect-from-host 和 --expect-to-host")
		}
		o.action = "file.copy"
		var fromID, srcPath, toID, dstPath, expectFrom, expectTo string
		for len(args) > 0 {
			switch args[0] {
			case "--from":
				if fromID != "" || len(args) < 3 {
					return errors.New("--from 仅可指定一次，且需要 ID 和源远端文件路径")
				}
				fromID, srcPath, args = args[1], args[2], args[3:]
			case "--to":
				if toID != "" || len(args) < 3 {
					return errors.New("--to 仅可指定一次，且需要 ID 和目标远端文件路径")
				}
				toID, dstPath, args = args[1], args[2], args[3:]
			case "--expect-from-host":
				if expectFrom != "" || len(args) < 2 {
					return errors.New("--expect-from-host 仅可指定一次，且需要主机名或 IP")
				}
				if err := hostidentity.ValidateExpected(args[1]); err != nil {
					return err
				}
				expectFrom, args = args[1], args[2:]
			case "--expect-to-host":
				if expectTo != "" || len(args) < 2 {
					return errors.New("--expect-to-host 仅可指定一次，且需要主机名或 IP")
				}
				if err := hostidentity.ValidateExpected(args[1]); err != nil {
					return err
				}
				expectTo, args = args[1], args[2:]
			case "--overwrite":
				if o.overwrite {
					return errors.New("--overwrite 不能重复")
				}
				o.overwrite, args = true, args[1:]
			case "--json":
				if o.json {
					return errors.New("--json 不能重复")
				}
				o.json, args = true, args[1:]
			default:
				return fmt.Errorf("未知参数: %s", args[0])
			}
		}
		o.transfer = control.TransferRequest{
			Direction:      control.TransferCopy,
			FromSessionID:  fromID,
			ToSessionID:    toID,
			SourcePath:     srcPath,
			DestPath:       dstPath,
			ExpectFromHost: expectFrom,
			ExpectToHost:   expectTo,
			Overwrite:      o.overwrite,
		}
		return control.ValidateTransferRequest(o.transfer)

	default:
		return errors.New("file 子命令仅支持 upload、download 或 copy")
	}
}

func resolveLocalPath(raw string) (string, error) {
	if filepath.IsAbs(raw) {
		return filepath.Clean(raw), nil
	}
	wd, err := cliGetwd()
	if err != nil {
		return "", fmt.Errorf("获取当前工作目录失败: %w", err)
	}
	return filepath.Join(wd, raw), nil
}

func runFileTransfer(o options, out, errOut io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	res, err := cliTransferFile(ctx, o.transfer, func(ev control.TransferEvent) {
		writeTransferProgress(errOut, ev)
	})
	if err != nil && res.Message == "" {
		res.Message = err.Error()
	}
	if res.Direction == "" {
		res.Direction = o.transfer.Direction
	}
	if res.PublishStatus == "" {
		res.PublishStatus = control.PublishNotPublished
	}
	if res.CleanupStatus == "" {
		res.CleanupStatus = control.CleanupNotNeeded
	}
	if writeErr := writeTransferResult(out, errOut, o.json, res); writeErr != nil {
		fmt.Fprintln(errOut, writeErr)
		return 1
	}
	if res.OK() && err == nil {
		return 0
	}
	return 1
}

// writeTransferProgress 始终向 stderr 输出简要阶段和进度，不输出凭据或文件正文。
func writeTransferProgress(errOut io.Writer, ev control.TransferEvent) {
	switch ev.Phase {
	case "plan":
		src := formatEndpoint(ev.Source)
		dst := formatEndpoint(ev.Target)
		fmt.Fprintf(errOut, "[%s] 传输计划: %s -> %s (通道: %s, 中转: %s)\n", ev.Direction, src, dst, ev.Channel, ev.Relay)
		if ev.Source != nil && ev.Source.Permissions != "" {
			fmt.Fprintf(errOut, "[%s] 源端权限: %s\n", ev.Phase, ev.Source.Permissions)
		}
		if ev.Target != nil && ev.Target.Permissions != "" {
			fmt.Fprintf(errOut, "[%s] 目标权限: %s\n", ev.Phase, ev.Target.Permissions)
		}
		if ev.Message != "" {
			fmt.Fprintf(errOut, "[%s] %s\n", ev.Phase, ev.Message)
		}
	case "transferring":
		if ev.TotalBytes > 0 {
			pct := float64(ev.TransferredBytes) * 100 / float64(ev.TotalBytes)
			if pct > 100 {
				pct = 100
			}
			extra := ""
			if ev.Retransmits > 0 {
				extra = fmt.Sprintf(" (重传 %d)", ev.Retransmits)
			}
			fmt.Fprintf(errOut, "[transferring] %d/%d 字节 (%.1f%%)%s\n", ev.TransferredBytes, ev.TotalBytes, pct, extra)
		} else {
			fmt.Fprintf(errOut, "[transferring] %d 字节\n", ev.TransferredBytes)
		}
	default:
		if ev.Message != "" {
			fmt.Fprintf(errOut, "[%s] %s\n", ev.Phase, ev.Message)
		} else {
			fmt.Fprintf(errOut, "[%s]\n", ev.Phase)
		}
	}
}

func formatEndpoint(ep *control.TransferEndpoint) string {
	if ep == nil {
		return "未知"
	}
	if ep.SessionID != "" {
		host := ""
		if ep.Hostname != "" {
			host = "@" + ep.Hostname
		}
		return fmt.Sprintf("%s%s:%s", ep.SessionID, host, ep.Path)
	}
	return fmt.Sprintf("local:%s", ep.Path)
}

func writeTransferResult(out, errOut io.Writer, asJSON bool, res control.TransferResult) error {
	if asJSON {
		return printJSON(out, res)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "方向: %s\n", res.Direction)
	if res.Channel != "" || res.Relay != "" {
		fmt.Fprintf(&b, "通道: %s (%s)\n", res.Channel, res.Relay)
	}
	fmt.Fprintf(&b, "源端: %s\n", formatEndpoint(&res.Source))
	fmt.Fprintf(&b, "目标: %s\n", formatEndpoint(&res.Target))
	fmt.Fprintf(&b, "阶段: %s\n", res.Phase)
	fmt.Fprintf(&b, "文件大小: %d 字节\n", res.FileBytes)
	if res.SourceSHA256 != "" {
		fmt.Fprintf(&b, "源端 SHA-256: %s\n", res.SourceSHA256)
	}
	if res.TargetSHA256 != "" {
		fmt.Fprintf(&b, "目标 SHA-256: %s\n", res.TargetSHA256)
	}
	fmt.Fprintf(&b, "发布状态: %s\n", res.PublishStatus)
	fmt.Fprintf(&b, "清理状态: %s\n", res.CleanupStatus)
	if res.FailedEndpoint != "" {
		fmt.Fprintf(&b, "失败端点: %s\n", res.FailedEndpoint)
	}
	if res.Message != "" {
		fmt.Fprintf(&b, "说明: %s\n", res.Message)
	}
	if res.Cleanup != nil && (res.CleanupStatus == control.CleanupFailed || res.CleanupStatus == control.CleanupUnknown) {
		fmt.Fprintf(&b, "清理详情: 端点=%s 临时路径=%s 请求ID=%s", res.Cleanup.Endpoint, res.Cleanup.TempPath, res.Cleanup.RequestID)
		if res.Cleanup.Message != "" {
			fmt.Fprintf(&b, " 原因=%s", res.Cleanup.Message)
		}
		b.WriteByte('\n')
		if res.Cleanup.SuggestedAction != "" {
			fmt.Fprintf(&b, "清理建议: %s\n", res.Cleanup.SuggestedAction)
		}
	}
	if res.SuggestedAction != "" {
		fmt.Fprintf(&b, "建议: %s\n", res.SuggestedAction)
	}
	if res.OK() {
		_, err := io.WriteString(out, b.String())
		return err
	}
	// 文本模式：已发布但清理异常时，保留成功凭据到 stdout，同时将清理警示写到 stderr。
	if res.PublishStatus == control.PublishPublished {
		if _, err := io.WriteString(out, b.String()); err != nil {
			return err
		}
		_, err := fmt.Fprintf(errOut, "文件已发布但临时文件清理异常，请仅核查残留临时路径，勿重新传输或删除目标文件。\n")
		return err
	}
	_, err := io.WriteString(errOut, b.String())
	return err
}
