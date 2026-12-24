// 本文件收集传统远端 Bash 的身份，并在受保护命令入队前核验。
package shell

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"whos-typing/internal/control"
	"whos-typing/internal/hostidentity"
)

const (
	remoteIdentityChannel = "remote_attach"
	identityTimeout       = 5 * time.Second
)

type remoteIdentityProbe struct {
	nonce    string
	identity hostidentity.Identity
}

func (r *remoteSession) clearIdentity() {
	r.identity = hostidentity.Unknown(remoteIdentityChannel)
	r.pendingIdentity = nil
}

func (r *remoteSession) observeIdentity(active *request, mark string) {
	parts := strings.Split(mark, ":")
	var probe *remoteIdentityProbe
	if len(parts) == 7 && parts[1] == "V" {
		if active == nil || active.remoteBinding != r || active.identityProbe == nil || active.identityProbe.nonce != parts[2] {
			return
		}
		probe = active.identityProbe
		parts = append([]string{"M"}, parts[3:]...)
	}
	if len(parts) != 4 && len(parts) != 5 {
		return
	}
	title, ok := decodeTitleContext(strings.Join(parts[:4], ":"))
	if ok && probe == nil {
		r.title = &title
	}
	identity := hostidentity.Unknown(remoteIdentityChannel)
	if len(parts) == 5 && len(mark) <= maxTitleMarker {
		identity = decodeIdentity(remoteIdentityChannel, parts[1], parts[2], parts[3], parts[4])
	}
	if probe == nil {
		r.pendingIdentity = &identity
	} else {
		probe.identity = identity
	}
}

func (r *remoteSession) commitPromptIdentity() {
	if r.pendingIdentity != nil {
		r.identity = r.identity.WithObservation(*r.pendingIdentity)
		r.pendingIdentity = nil
	} else {
		r.identity = hostidentity.Unknown(remoteIdentityChannel)
	}
}

func decodeIdentity(channel, encodedUser, encodedHost, encodedDir, encodedIPs string) hostidentity.Identity {
	user, _ := decodeManagedField(encodedUser, 256)
	host, _ := decodeManagedField(encodedHost, 256)
	dir, _ := decodeManagedField(encodedDir, 4096)
	ips, _ := decodeManagedField(encodedIPs, 4096)
	return hostidentity.Observe(channel, host, ips, user, dir)
}

// SessionIdentity 返回本次接入绑定的快照，不探测 Shell 或使用标题。
func (s *Session) SessionIdentity() hostidentity.Identity {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionIdentityLocked()
}

func (s *Session) sessionIdentityLocked() hostidentity.Identity {
	if r := s.remote; r != nil {
		if !s.closed && !r.attaching && r.identity.Status != "" {
			return r.identity
		}
		return hostidentity.Unknown(remoteIdentityChannel)
	}
	return hostidentity.Unknown("local")
}

// StartCheckedCommand 使用同一输入队列执行独立探测，通过后才登记业务命令。
func (s *Session) StartCheckedCommand(ctx context.Context, command, expect string, async bool, register func() *control.Command) (_ control.WaitResult, err error) {
	if command == "" {
		return nil, errors.New("命令不能为空")
	}
	if strings.IndexByte(command, 0) >= 0 {
		return nil, errors.New("远端命令不能包含 NUL 字节")
	}
	ctx, cancel := context.WithTimeout(ctx, identityTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, identityAdmissionError(expect, err)
	}
	s.mu.Lock()
	r := s.remote
	if r == nil || r.attaching || s.closed {
		s.mu.Unlock()
		return nil, hostidentity.Unknown(remoteIdentityChannel).Check(expect)
	}
	group, err := s.foregroundGroup()
	if err != nil || group != r.group {
		r.clearIdentity()
		s.mu.Unlock()
		return nil, hostidentity.Unknown(remoteIdentityChannel).Check(expect)
	}
	probe := &remoteIdentityProbe{nonce: rand.Text(), identity: hostidentity.Unknown(remoteIdentityChannel)}
	refresh := "__wt_ident_" + r.token
	ips := `"${__wt_ips_` + r.token + `-}"`
	report := "__wt_report_" + r.token
	line := fmt.Sprintf("if builtin declare -F %s >/dev/null; then %s; %s(){ %s }; %s; unset -f %s; fi; __wt_restore_%s",
		refresh, refresh, report, bashTitlePrompt("\\036WT:"+r.token+":M:V:"+probe.nonce, ips), report, report, r.token)
	owner := s.owner
	wait, err := s.startCommandLocked(line, nil, false, probe, nil)
	input, busy := s.attachActivity.input, s.attachActivity.busy
	s.mu.Unlock()
	if err != nil {
		return nil, identityAdmissionError(expect, err)
	}
	result := wait(ctx)
	if result.Output != nil {
		_ = result.Output.Close()
		_ = os.Remove(result.Output.Name())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	defer func() {
		// 只撤销本次探测取得的控制权，保留同时发生的接管和后续命令。
		if err != nil && owner == ControlHuman && s.owner == ControlAgent && s.attachActivity.busy == busy {
			s.stopIdle()
			s.setControl(ControlHuman)
		}
	}()
	if s.remote != r || !r.ready || s.closed || s.owner != ControlAgent || input != s.attachActivity.input || busy != s.attachActivity.busy {
		return nil, hostidentity.Unknown(remoteIdentityChannel).Check(expect)
	}
	if err := ctx.Err(); err != nil {
		return nil, identityAdmissionError(expect, err)
	}
	if result.Err != nil {
		r.clearIdentity()
		return nil, identityAdmissionError(expect, result.Err)
	}
	if current, err := s.foregroundGroup(); err != nil || current != r.group {
		r.clearIdentity()
		return nil, r.identity.Check(expect)
	}
	i := probe.identity
	if i.Status != "unknown" {
		i.Status = "verified"
	}
	r.identity = i
	if err := i.Check(expect); err != nil {
		return nil, err
	}
	return s.startCommandLocked(command, nil, async, nil, register)
}

func identityAdmissionError(expect string, err error) error {
	return fmt.Errorf("无法核验远端主机身份（业务命令未发送），期望 %q：%w", expect, err)
}

// identityForeground 核对探测与受保护命令在真正写入前仍指向原绑定。
func (s *Session) identityForeground(req *request) bool {
	if !req.verifiedRemote && req.identityProbe == nil {
		return true
	}
	group, err := s.foregroundGroup()
	if err == nil && s.remote == req.remoteBinding && group == req.remoteBinding.group {
		return true
	}
	req.remoteBinding.ready = false
	req.remoteBinding.clearIdentity()
	return false
}
