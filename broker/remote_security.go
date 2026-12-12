package main

import (
	"context"
	"errors"
	"regexp"
	"slices"
)

var secretRedactor = regexp.MustCompile(`(?i)\b(?:gh[pousr]_[a-z0-9_]+|github_pat_[a-z0-9_]+|sk-[a-z0-9_-]+|AKIA[A-Z0-9]{16}|Bearer[ \t]+[a-z0-9._~+/=-]+|(?:password|senha|token)\s*=\s*(?:"[^"\r\n]*"|'[^'\r\n]*'|[^\s;]+))`)

func redactSecrets(s string) string { return secretRedactor.ReplaceAllString(s, "[SEGREDO OCULTO]") }

// Discovery fails closed for revoked links or when hello reports another owner.
func (b *broker) liveRemotePermissions(ctx context.Context, grant string, companies []company) remoteAccess {
	access := b.remotePermissions(ctx, grant, companies)
	ctx, cancel := context.WithTimeout(ctx, hubReadTimeout)
	defer cancel()
	checked := map[string]bool{}
	check := func(actor remoteActor) bool {
		key := actor.key()
		if ok, found := checked[key]; found {
			return ok
		}
		_, err := b.liveRemoteActor(ctx, grant, []remoteActor{actor})
		checked[key] = err == nil
		return err == nil
	}
	for id, actor := range access.vms {
		if _, err := b.authorizeVM(ctx, grant, actor); err != nil {
			delete(access.vms, id)
		}
	}
	access.mac = slices.DeleteFunc(access.mac, func(actor remoteActor) bool { return !check(actor) })
	access.whatsapp = slices.DeleteFunc(access.whatsapp, func(actor remoteActor) bool { return !check(actor) })
	return access
}

func (b *broker) liveRemoteActor(ctx context.Context, grant string, actors []remoteActor) (remoteActor, error) {
	ctx, cancel := context.WithTimeout(ctx, hubReadTimeout)
	defer cancel()
	type check struct {
		actor remoteActor
		err   error
	}
	results := make(chan check, len(actors))
	for _, actor := range actors {
		go func() {
			reply, err := b.identityHello(ctx, grant, actor.company)
			if err == nil && identityFromHello(reply).UserID != actor.id {
				err = errors.New("O owner_id do hub não corresponde ao vínculo.")
			}
			results <- check{actor, err}
		}()
	}
	var failure error = errors.New("Não foi possível verificar a identidade ao vivo no hub.")
	for range actors {
		select {
		case out := <-results:
			if out.err == nil {
				return out.actor, nil
			}
			if out.err == errReconnect || failure != errReconnect {
				failure = out.err
			}
		case <-ctx.Done():
			return remoteActor{}, failure
		}
	}
	return remoteActor{}, failure
}
