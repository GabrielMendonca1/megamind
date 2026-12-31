package engine

import (
	"context"

	"megamind/node/internal/agentlogin"
)

func (e *Engine) Usage(ctx context.Context, account string) ([]agentlogin.Provider, error) {
	if e.checkWriteAccountLocked(account) != nil {
		return nil, ErrAccountChanged
	}
	providers, err := agentlogin.Usage(ctx)
	if e.checkWriteAccountLocked(account) != nil {
		return nil, ErrAccountChanged
	}
	return providers, err
}

func (e *Engine) SwitchAgent(ctx context.Context, account, provider, name string) error {
	e.op.Lock()
	defer e.op.Unlock()
	if e.checkWriteAccountLocked(account) != nil {
		return ErrAccountChanged
	}
	defer e.HiveChanged()
	return agentlogin.Switch(ctx, provider, name)
}

func (e *Engine) AgentProviders(account string) ([]agentlogin.LinkedProvider, error) {
	if e.checkWriteAccountLocked(account) != nil {
		return nil, ErrAccountChanged
	}
	providers, err := agentlogin.Providers()
	if e.checkWriteAccountLocked(account) != nil {
		return nil, ErrAccountChanged
	}
	return providers, err
}

// ManageAgent changes one of the Agent's saved logins on this computer.
func (e *Engine) ManageAgent(ctx context.Context, account string, change agentlogin.Change) error {
	e.op.Lock()
	defer e.op.Unlock()
	if e.checkWriteAccountLocked(account) != nil {
		return ErrAccountChanged
	}
	defer e.HiveChanged()
	return agentlogin.Manage(ctx, change)
}
