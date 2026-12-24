// 本文件提供 Linux 和 macOS 通用的远端身份采集脚本。
package hostidentity

import (
	_ "embed"
	"encoding/base64"
	"net/netip"
	"strings"
)

// IPsShell 输出可见接口地址。调用方负责按 IP 类型解析及去重。
//
//go:embed interfaces.sh
var ipsScript string

// IPsShell 保持单行，以便 Bash 接入脚本经过 PTY 时仍是单条输入。
var IPsShell = strings.Join(strings.Fields(ipsScript), " ")

// HostnameShell 先读取系统主机名，再回退到内核节点名。
const HostnameShell = `command hostname 2>/dev/null || command uname -n 2>/dev/null`

// guardLauncher 只把固定脚本与 Base64 参数交给登录 Shell。
const guardLauncher = `wt_decode() {
    wt_text=$(printf %s "$1" | command base64 -d 2>/dev/null && printf .) ||
        wt_text=$(printf %s "$1" | command base64 -D 2>/dev/null && printf .) ||
        { printf "%s\n" "无法解码远端主机校验请求（业务命令未执行）" >&2; return 125; }
    printf %s "$wt_text"
}
wt_script=$(wt_decode "$1") || exit 125
wt_command=$(wt_decode "$2") || exit 125
wt_expected=$(wt_decode "$3") || exit 125
exec sh -c "${wt_script%.}" sh "${wt_expected%.}" "${wt_command%.}" "$4"`

// GuardedCommand 在同一 SSH 请求内校验主机，匹配后才启动用户的远端 Shell。
func GuardedCommand(expect, command string) string {
	script := `wt_host=$(` + HostnameShell + `)
wt_ips=$(` + IPsShell + `)
if [ "$3" = ip ]; then
	# 统一 IPv6 的分组、零压缩和内嵌 IPv4 表示。
	wt_match=$(printf '%s\n' "$wt_ips" | LC_ALL=C command awk -v expected="$1" '
		function key(s,   a,b,c,d,i,n,m,k,left,right,result,tail) {
			s=tolower(s);
			if (index(s,":")==0) return s;
			if (s ~ /\./) {
				tail=s; sub(/^.*:/,"",tail); split(tail,d,".");
				sub(/[^:]*$/,"",s); s=s sprintf("%x:%x",d[1]*256+d[2],d[3]*256+d[4]);
			}
			k=index(s,"::");
			if (k) {
				left=substr(s,1,k-1); right=substr(s,k+2);
				n=(left=="" ? 0 : split(left,a,":")); m=(right=="" ? 0 : split(right,b,":"));
				for(i=1;i<=n;i++) c[i]=a[i];
				for(i=n+1;i<=8-m;i++) c[i]="0";
				for(i=1;i<=m;i++) c[8-m+i]=b[i];
			} else { if (split(s,c,":")!=8) return ""; }
			for(i=1;i<=8;i++) { sub(/^0+/,"",c[i]); result=result ":" c[i]; }
			return result;
		}
		$0!="" && key($0)==key(expected) { print "yes"; exit }
	' 2>/dev/null)
else
	wt_match=$(printf '%s\n' "$wt_host" | LC_ALL=C command awk -v expected="$1" '
		/^[a-zA-Z0-9_][a-zA-Z0-9_.-]*$/ {
			host=tolower($0); short=host; sub(/\..*$/,"",short);
			if (tolower(expected)==host || tolower(expected)==short) print "yes";
		}
	' 2>/dev/null)
fi
if [ "$wt_match" = yes ]; then
	exec "${SHELL:-/bin/sh}" -c "$2"
fi
if [ -z "$wt_host$wt_ips" ]; then
	printf '无法核验远端主机身份（业务命令未执行），期望 "%s"\n' "$1" >&2
else
	printf '远端主机校验失败或无法核验（业务命令未执行），期望 "%s"，实际主机名 "%s"，IP [%s]\n' "$1" "$(printf '%s' "$wt_host" | command tr -cd 'a-zA-Z0-9_.-')" "$(printf '%s' "$wt_ips" | command tr '\n' ' ')" >&2
fi
exit 125`
	kind := "host"
	if _, err := netip.ParseAddr(expect); err == nil {
		kind = "ip"
	}
	encode := func(value string) string {
		return "'" + base64.StdEncoding.EncodeToString([]byte(value)) + "'"
	}
	return "sh -c '" + guardLauncher + "' sh " + encode(script) + " " + encode(command) + " " + encode(expect) + " " + kind
}
