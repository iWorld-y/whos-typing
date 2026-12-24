// 本文件在受管 Bash 的独立状态通道中核验主机。
package shell

import (
	"context"
	"crypto/rand"
	"errors"

	"whos-typing/internal/control"
	"whos-typing/internal/hostidentity"
)

const managedIdentityChannel = "managed_ssh"

type managedIdentityProbe struct {
	id      string
	result  chan hostidentity.Identity
	aborted chan struct{}
}

// abortIdentityProbeLocked 取消当前核验并立即唤醒等待方。
func (s *ManagedSession) abortIdentityProbeLocked() {
	if p := s.identityProbe; p != nil {
		s.identityProbe = nil
		close(p.aborted)
	}
}

// SessionIdentity 返回受管 Bash 的身份快照，不发送远端消息。
func (s *ManagedSession) SessionIdentity() hostidentity.Identity {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionIdentityLocked()
}

func (s *ManagedSession) sessionIdentityLocked() hostidentity.Identity {
	if s.closed || s.disconnected || s.bashExit != nil || s.identity.Status == "" {
		return hostidentity.Unknown(managedIdentityChannel)
	}
	return s.identity
}

// StartCheckedCommand 等到当前 Bash 的核验回执后才准入和登记业务命令。
func (s *ManagedSession) StartCheckedCommand(ctx context.Context, command, expect string, async bool, register func() *control.Command) (control.WaitResult, error) {
	ctx, cancel := context.WithTimeout(ctx, identityTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, identityAdmissionError(expect, err)
	}
	s.mu.Lock()
	if err := s.checkCommandLocked(command); err != nil {
		s.mu.Unlock()
		return nil, identityAdmissionError(expect, err)
	}
	probe := &managedIdentityProbe{
		id: rand.Text(), result: make(chan hostidentity.Identity, 1), aborted: make(chan struct{}),
	}
	s.identityProbe = probe
	s.sendMessageLocked(map[string]any{"t": "verify", "id": probe.id}, nil)
	s.mu.Unlock()
	var identity hostidentity.Identity
	var err error
	select {
	case identity = <-probe.result:
	case <-probe.aborted:
	case <-s.readerDone:
		err = errors.New("受管 Bash 已结束")
	case <-ctx.Done():
		err = ctx.Err()
	}
	s.mu.Lock()
	if s.identityProbe != probe {
		s.mu.Unlock()
		return nil, identityAdmissionError(expect, errors.New("受管 SSH 核验已中止"))
	}
	s.identityProbe = nil
	if err == nil {
		err = ctx.Err()
	}
	if err == nil && (s.closed || s.disconnected || s.bashExit != nil) {
		err = errors.New("受管 Bash 已结束")
	}
	if err != nil {
		s.identity = hostidentity.Unknown(managedIdentityChannel)
		s.armIdle()
		s.mu.Unlock()
		return nil, identityAdmissionError(expect, err)
	}
	if identity.Status != "unknown" {
		identity.Status = "verified"
	}
	s.identity = identity
	if err := identity.Check(expect); err != nil {
		s.armIdle()
		s.mu.Unlock()
		return nil, err
	}
	wait, err := s.startCommandLocked(command, nil, async, register)
	s.mu.Unlock()
	if err == nil {
		s.display("\r\n[CLI] " + sanitizeCommandText(command) + "\r\n")
	}
	return wait, err
}
