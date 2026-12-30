package mcp

import (
	"context"
	"encoding/json"
)

// ChannelSession binds both reading and citing to one person's open session.
type ChannelSession struct {
	Company, Project string
	Read             func(context.Context, ChannelRequest) (any, error)
	Issued           func(json.RawMessage) bool
}

type ChannelRequest struct {
	Channel, Chat, Query string
	Limit, Offset        int
}

func (t *turn) readChannels(ctx context.Context) Reply {
	page, refusal := t.v.channels.read(ctx, raw(t.publicArgs()))
	if page == nil {
		return refusal
	}
	return t.answer(page)
}

// read serves read_channels; without a page it says why.
func (s *ChannelSession) read(ctx context.Context, args json.RawMessage) (page any, refusal Reply) {
	var q ChannelRequest
	if json.Unmarshal(args, &q) != nil || q.Chat == "" && q.Query != "" || q.Chat != "" && (q.Channel == "" || q.Offset != 0) {
		return nil, invalid("chat", "Read or search one chat or label at a time.", "channel and chat", "List with no arguments first.")
	}
	if s != nil {
		if page, err := s.Read(ctx, q); err == nil {
			return page, Reply{}
		}
	}
	return nil, toolError("not_available", "Could not read channels for this session. The person can check with mm channels in a terminal; you cannot.", nil)
}

// A well-formed ref is not enough: it must have been issued here for a
// still-allowed source, and the task must be in the same company and project.
func (t *turn) checkSources(ctx context.Context, slug string, args object) bool {
	sources, ok := args["sources"].([]any)
	if !ok || len(sources) == 0 {
		return ok
	}
	if t.s.Channels == nil {
		return false
	}
	r := t.s.Channels(ctx, t.me.ID)
	if r == nil || r.Company != slug {
		return false
	}
	if task := t.arg("task"); task != "" {
		work, failure := t.hub(ctx, slug, "read_workers", object{"task": task})
		if failure.Result != nil || asObject(work)["project"] != r.Project {
			return false
		}
	} else {
		if project := t.arg("project"); project != "" && project != r.Project {
			return false
		}
		args["project"] = r.Project
	}
	return r.Issued(raw(sources))
}
