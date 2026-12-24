// Package hostidentity 处理远端 Bash 观测值与执行目标匹配。
package hostidentity

import (
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Identity 是同一远端执行上下文的身份快照。
type Identity struct {
	Channel  string   `json:"channel"`
	Status   string   `json:"status"`
	Hostname string   `json:"hostname,omitempty"`
	IPs      []string `json:"ips"`
	User     string   `json:"user,omitempty"`
	CWD      string   `json:"cwd,omitempty"`
}

var validHostname = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,254}$`)

// Unknown 返回指定通道的空身份。
func Unknown(channel string) Identity {
	return Identity{Channel: channel, Status: "unknown", IPs: []string{}}
}

// Observe 检查远端观测值，过滤控制字符并规范化接口地址。
func Observe(channel, hostname, ips, user, cwd string) Identity {
	i := Unknown(channel)
	if validHostname.MatchString(hostname) {
		i.Hostname = hostname
	}
	for _, value := range strings.Fields(ips) {
		if ip, err := netip.ParseAddr(value); err == nil && ip.Zone() == "" && !ip.IsUnspecified() && !ip.IsMulticast() {
			value = ip.String()
			if !slices.Contains(i.IPs, value) {
				i.IPs = append(i.IPs, value)
			}
		}
	}
	if safeText(user, 256) {
		i.User = user
	}
	if safeText(cwd, 4096) {
		i.CWD = cwd
	}
	if i.Hostname != "" || len(i.IPs) != 0 {
		i.Status = "cached"
	}
	return i
}

func safeText(s string, limit int) bool {
	return len(s) <= limit && utf8.ValidString(s) && strings.IndexFunc(s, unicode.IsControl) < 0
}

// Cached 将身份投影为发现接口返回的缓存快照。
func (i Identity) Cached() Identity {
	if i.Status == "verified" {
		i.Status = "cached"
	}
	return i
}

// WithObservation 保留仍对应同一观测快照的实时核验状态。
func (i Identity) WithObservation(next Identity) Identity {
	if i.Status == "verified" && i.Hostname == next.Hostname && i.User == next.User && i.CWD == next.CWD && slices.Equal(i.IPs, next.IPs) {
		return i
	}
	return next
}

// ValidateExpected 只接受单个主机名或无区域标识的 IP。
func ValidateExpected(expect string) error {
	if ip, err := netip.ParseAddr(expect); (err == nil && ip.Zone() == "") || validHostname.MatchString(expect) {
		return nil
	}
	return fmt.Errorf("--expect-host 需要一个主机名或 IP，收到 %q", expect)
}

// Check 匹配完整或短主机名，或匹配一个精确的接口地址。
func (i Identity) Check(expect string) error {
	if err := ValidateExpected(expect); err != nil {
		return err
	}
	if i.Status != "unknown" {
		if ip, err := netip.ParseAddr(expect); err == nil {
			if slices.Contains(i.IPs, ip.String()) {
				return nil
			}
		} else {
			short, _, _ := strings.Cut(i.Hostname, ".")
			if strings.EqualFold(i.Hostname, expect) || strings.EqualFold(short, expect) {
				return nil
			}
		}
		return fmt.Errorf("远端主机校验失败（命令未发送），期望 %q，实际主机名 %q，IP %v", expect, i.Hostname, i.IPs)
	}
	return fmt.Errorf("无法核验远端主机身份（命令未发送），期望 %q", expect)
}
