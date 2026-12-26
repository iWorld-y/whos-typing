// info.go 提供无需连接终端的本地选项。
package main

import (
	"fmt"
	"io"

	"whos-typing"
)

const usage = `用法: whos-typing-cli [--session ID] [--expect-host HOST] [--timeout 时间] [--] '命令'
      whos-typing-cli [--session ID] [--expect-host HOST] --async [--json] [--] '命令'
      whos-typing-cli command status COMMAND_ID [--json]
      whos-typing-cli command wait COMMAND_ID [--timeout 时间] [--json]
      whos-typing-cli [--session ID] attach --remote --shell bash [--auto [--wait-stable 时间]] [--json]
      whos-typing-cli [--session ID] session {read|release|focus}
      whos-typing-cli --session ID session paste --stdin
      whos-typing-cli [--session ID] session status [--json]
      whos-typing-cli session {list|current} [--json]
      whos-typing-cli tab new [--focus] [--json]
      whos-typing-cli tab rename --tab ID '标题'
      whos-typing-cli [--session ID] session split --direction {right|down} [--focus] [--json]
      whos-typing-cli --session ID [--expect-host HOST] file upload [--overwrite] [--json] LOCAL REMOTE
      whos-typing-cli --session ID [--expect-host HOST] file download [--overwrite] [--json] REMOTE LOCAL
      whos-typing-cli file copy --from ID SOURCE --to ID DEST [--expect-from-host HOST] [--expect-to-host HOST] [--overwrite] [--json]
      whos-typing-cli ssh [--config 文件] {connect|status|disconnect} TARGET
      whos-typing-cli ssh [--config 文件] run [--expect-host HOST] TARGET '命令'
      whos-typing-cli --help
      whos-typing-cli --version

--expect-host 在远端执行或单端文件传输前匹配完整主机名、短主机名或接口 IP，失败时拒绝。
file upload/download/copy 仅支持已接入的远端 Bash 单文件 ZMODEM 传输；远端须为绝对文件路径，默认禁止覆盖。
file copy 经本机内存转发，不落盘，两端须为不同的完整会话 ID；进度写标准错误，--json 标准输出仅一份结果。
ssh status 仅查询 SSH 复用传输。会话身份可用 session list/current/status --json 查询。
--async 受理后返回 command_id。等待超时后用同一 ID 查询或继续等待，不要重跑。
command status 和 wait 只返回状态、耗时和退出码等信息。wait 完成时返回原退出码。
多个会话时，执行、读取、控制、接入和分屏必须指定 --session。
自动接入等待目标静默 500ms，默认等待上限 3s。--wait-stable 0 关闭等待。
接入的 --json 输出最终结果，确认或手动接入说明写入标准错误。
新窗口的完整 ID 如 session_01、tab_01，请原样使用；旧窗口的 ID 格式可能不同。
要操作“这个会话”，先查询 session current --json，再固定返回的 ID。`

// handleLocalOption 处理无需连接终端的本地选项。
func handleLocalOption(args []string, out io.Writer) bool {
	if len(args) != 1 {
		return false
	}
	switch args[0] {
	case "--help":
		fmt.Fprintln(out, usage)
	case "--version":
		fmt.Fprintln(out, "whos-typing-cli", whostyping.Version())
	default:
		return false
	}
	return true
}
