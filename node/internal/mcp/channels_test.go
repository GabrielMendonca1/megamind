package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestChannelToolIsLocalAndBound(t *testing.T) {
	f := newFixture(t, []string{"blue"}, nil)
	f.s.Hub = func(context.Context, string, string, any) (Reply, error) {
		t.Fatal("a local channel call contacted the hub")
		return Reply{}, nil
	}
	f.s.Channels = func(_ context.Context, id string) *ChannelSession {
		if id != mine {
			t.Fatal("not the bound session")
		}
		return &ChannelSession{Read: func(_ context.Context, q ChannelRequest) (any, error) {
			if q != (ChannelRequest{Channel: "gmail", Limit: 4, Offset: 12}) {
				t.Fatal(q)
			}
			return object{"items": []any{}}, nil
		}}
	}
	if _, failed := f.call(t, caller{}, "read_channels", object{"session_id": mine}); !failed {
		t.Fatal("unbound caller read channels")
	}
	bound := caller{session: mine, readOnly: true}
	if _, failed := f.call(t, bound, "read_channels", object{"channel": "gmail", "limit": 4, "offset": 12}); failed {
		t.Fatal("did not handle the local read")
	}
	if _, failed := f.call(t, bound, "read_channels", object{"company": "blue"}); !failed {
		t.Fatal("call chose its company")
	}
}

func TestChannelSourcesOnAnExistingTask(t *testing.T) {
	f := newFixture(t, []string{"blue", "red"}, []string{"read_workers", "start_workers"})
	sources := []any{object{"channel": "gmail", "ref": sourceRef}}
	f.s.Channels = func(context.Context, string) *ChannelSession {
		return &ChannelSession{Company: "blue", Project: "site", Issued: func(in json.RawMessage) bool {
			return string(in) == string(raw(sources))
		}}
	}
	args := object{"task": "abcdefghijklmno", "sources": sources, "company": "red"}
	call := func(fail bool, calls int64) {
		t.Helper()
		text, failed := f.call(t, caller{session: mine}, "start_workers", args)
		if failed != fail || failed && !strings.Contains(text, `"field":"sources"`) || f.hub.Load() != calls {
			t.Fatal(text, f.hub.Load())
		}
	}
	call(true, 0) // another company
	args["company"] = "blue"
	f.payload = object{"project": "elsewhere"}
	call(true, 1) // only the task lookup
	f.payload = object{"project": "site"}
	call(false, 3) // lookup then start
}
