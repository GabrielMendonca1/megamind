package megamind

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// Protocol revisions, the implicit caller session, derived idempotency keys
// and the wake bus behind the waiting tools (mcp_tools.go).

// Protocol revisions this gateway serves, newest first. 2025-03-26 is the
// legacy revision every existing Megamind client pins.
var omniProtocolVersions = []string{"2026-07-28", "2025-11-25", "2025-06-18", "2025-03-26"}

const omniProtocolLegacy = "2025-03-26"
const omniProtocolStateless = "2026-07-28"

// Value rules shared by the catalog checks (mcp_tools.go).
var (
	v8ArgSession = omniAll(omniText(1, 200), omniStringIs(omniNote))
	v8ArgQuery   = omniAll(omniText(2, 200), omniStringIs(omniNoNUL))
	v8ArgIDList  = func(v any) bool { return omniValidIDs(v) }
	v8ArgAreas   = omniValidAreas
)

// --- implicit caller session and derived idempotency ---

const omniImplicitHarness = "mcp"
const omniImplicitProject = "mcp"

// omniImplicitSessionID is stable per device: a client that never calls
// hello still has one caller identity for sends, asks and its inbox.
func omniImplicitSessionID(device string) string {
	sum := sha256.Sum256([]byte("megamind-mcp-implicit:" + device))
	h := hex.EncodeToString(sum[:16])
	return h[0:8] + "-" + h[8:12] + "-4" + h[13:16] + "-8" + h[17:20] + "-" + h[20:32]
}

// omniCallerSession returns the session_id the caller passed, or the
// device's implicit session, creating or refreshing its presence row. The
// implicit row is never listed, addressed by ref or label, or routed to.
func omniCallerSession(s omniScope, a map[string]any) (string, *omniFailure) {
	if id := omniArgString(a, "session_id"); id != "" {
		return id, nil
	}
	return omniEnsureImplicit(s, omniImplicitSessionID(s.device.Id), "MCP client", "mcp/implicit", "")
}

// omniPersonalSessionID is the stable caller identity of the device's
// personal sessions (folders outside company projects): mm sends it so that
// a personal session reaches the hub as the owner's agent without a
// presence of its own. Like the implicit session it is never listed,
// addressed or routed to; it is never the desktop (the person typing).
func omniPersonalSessionID(device string) string {
	sum := sha256.Sum256([]byte("megamind-mcp-personal:" + device))
	h := hex.EncodeToString(sum[:16])
	return h[0:8] + "-" + h[8:12] + "-4" + h[13:16] + "-8" + h[17:20] + "-" + h[20:32]
}

// omniEnsureImplicit creates or refreshes an implicit caller row (harness
// mcp) of this device.
func omniEnsureImplicit(s omniScope, id, label, client, folder string) (string, *omniFailure) {
	now := time.Now()
	agent, err := s.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": id})
	if err != nil {
		col, err := s.app.FindCollectionByNameOrId("mm_agents")
		if err != nil {
			return "", omniFail("upstream_unavailable")
		}
		agent = core.NewRecord(col)
		agent.Set("session_id", id)
		agent.Set("registered_at", now)
		agent.Set("status_since", now)
	} else if agent.GetString("device") != s.device.Id || agent.GetString("owner") != s.user.Id {
		return "", omniFail("forbidden")
	} else if !agent.GetBool("closed") && now.Sub(agent.GetDateTime("last_seen").Time()) < 30*time.Second {
		return id, nil
	}
	agent.Set("device", s.device.Id)
	agent.Set("owner", s.user.Id)
	agent.Set("owner_name", omniOwnerName(s.user))
	agent.Set("device_label", s.device.GetString("label"))
	agent.Set("project", omniImplicitProject)
	agent.Set("harness", omniImplicitHarness)
	agent.Set("label", label)
	agent.Set("idle", true)
	agent.Set("closed", false)
	agent.Set("client", client)
	if folder != "" {
		agent.Set("cwd", folder)
	}
	agent.Set("last_seen", now)
	if err := s.app.Save(agent); err != nil {
		return "", omniFail("upstream_unavailable")
	}
	return id, nil
}

// omniImplicit reports a row that only stands for an MCP client without hello.
func omniImplicit(r *core.Record) bool {
	return r != nil && r.GetString("harness") == omniImplicitHarness
}

// omniDerivedRequestID makes a retried call idempotent without a client key:
// the same caller, tool and arguments inside one 60-second window share it.
func omniDerivedRequestID(device, tool string, a map[string]any, now time.Time) string {
	canonical, _ := json.Marshal(a) // map keys are sorted by encoding/json
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%d|%s", device, tool, now.Unix()/60, canonical)))
	h := hex.EncodeToString(sum[:16])
	return h[0:8] + "-" + h[8:12] + "-4" + h[13:16] + "-8" + h[17:20] + "-" + h[20:32]
}

// --- failures ---

// omniNearest returns up to n candidates closest to value (case-insensitive
// edit distance, prefix and containment first).
func omniNearest(value string, options []string, n int) []string {
	v := strings.ToLower(strings.TrimLeft(value, "@#"))
	type scored struct {
		s string
		d int
	}
	list := []scored{}
	for _, o := range options {
		lo := strings.ToLower(strings.TrimLeft(o, "@#"))
		d := omniEditDistance(v, lo)
		if strings.HasPrefix(lo, v) || strings.Contains(lo, v) || strings.Contains(v, lo) {
			d = 0
		}
		if d <= max(2, len(v)/2) {
			list = append(list, scored{o, d})
		}
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].d < list[j].d })
	out := []string{}
	for i := 0; i < len(list) && i < n; i++ {
		out = append(out, list[i].s)
	}
	return out
}

func omniEditDistance(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	prev := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur := make([]int, len(rb)+1)
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(rb)]
}

var omniDefaultHints = map[string]string{
	"invalid_request":      "Check the tool's input schema.",
	"not_found":            "Call get_status or search_workspace to find the right id.",
	"forbidden":            "This needs a permission you do not have.",
	"conflict":             "Read the current state and retry.",
	"rate_limited":         "Wait a minute and retry.",
	"no_active_session":    "Start one with start_session.",
	"upstream_unavailable": "Retry shortly.",
	"secret_detected":      "Remove the credential from the text.",
}

// --- wake bus for await and wait_s ---

// omniWake is closed and replaced on every write a waiter may care about.
// Waiters also re-check on a short tick, so a missed wake only costs latency.
var omniWake = struct {
	sync.Mutex
	ch chan struct{}
}{ch: make(chan struct{})}

func omniWakeAll() {
	omniWake.Lock()
	close(omniWake.ch)
	omniWake.ch = make(chan struct{})
	omniWake.Unlock()
}

func omniWakeChan() <-chan struct{} {
	omniWake.Lock()
	defer omniWake.Unlock()
	return omniWake.ch
}

func omniWakeBind(app core.App) {
	wake := func(e *core.RecordEvent) error { omniWakeAll(); return e.Next() }
	for _, c := range []string{"mm_messages", "mm_requests", omniCommands, "mm_chat_messages", "mm_board", "mm_claims"} {
		app.OnRecordAfterCreateSuccess(c).BindFunc(wake)
		app.OnRecordAfterUpdateSuccess(c).BindFunc(wake)
	}
	// Session creation (e.g. open completing) and closing wake awaiters, but
	// routine last_seen heartbeats on mm_agents must not storm all waiters.
	app.OnRecordAfterCreateSuccess("mm_agents").BindFunc(wake)
	app.OnRecordAfterUpdateSuccess("mm_agents").BindFunc(func(e *core.RecordEvent) error {
		if e.Record != nil && e.Record.GetBool("closed") != e.Record.Original().GetBool("closed") {
			omniWakeAll()
		}
		return e.Next()
	})
}

const (
	omniHeldPerDevice = 4
	omniHeldGlobal    = 256
)

var omniHeld = struct {
	sync.Mutex
	total   int
	devices map[string]int
}{devices: make(map[string]int)}

func omniAcquireHold(device string) (release func()) {
	omniHeld.Lock()
	defer omniHeld.Unlock()
	if omniHeld.total >= omniHeldGlobal || omniHeld.devices[device] >= omniHeldPerDevice {
		return nil
	}
	omniHeld.total++
	omniHeld.devices[device]++
	return func() {
		omniHeld.Lock()
		defer omniHeld.Unlock()
		omniHeld.total--
		omniHeld.devices[device]--
		if omniHeld.devices[device] == 0 {
			delete(omniHeld.devices, device)
		}
	}
}

const (
	// A wake is probed after a short debounce so one burst of writes costs one
	// probe; further wake-driven probes of the same waiter keep a minimum gap.
	omniWakeDebounce = 25 * time.Millisecond
	omniWakeMinGap   = 250 * time.Millisecond
	// Without a wake, waiters re-check only for time-based transitions.
	omniIdlePollStep = 5 * time.Second
)

func (s omniScope) waitUntil(seconds int, check func() bool) bool {
	if seconds <= 0 {
		return check()
	}
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	// Take the wake channel before probing: a write that lands after the probe
	// read its rows still closes this channel.
	wake := omniWakeChan()
	// The immediate probe is needed for every call, even if the hold is refused.
	if check() {
		return true
	}
	release := omniAcquireHold(s.device.Id)
	if release == nil {
		if s.waitLimited != nil {
			*s.waitLimited = true
		}
		return false
	}
	defer release()
	return omniWaitWake(wake, time.Now().Add(omniIdlePollStep), deadline, s.done, check)
}

// omniWaitBetweenProbes waits for check to pass, probing after wakes and at
// next (then every omniIdlePollStep) until the deadline.
func omniWaitBetweenProbes(next, deadline time.Time, done <-chan struct{}, check func() bool) bool {
	return omniWaitWake(omniWakeChan(), next, deadline, done, check)
}

// omniWaitWake probes soon after a wake (omniWakeDebounce) instead of on a
// fixed one-second tick. Under a steady stream of writes one waiter probes at
// most once per omniWakeMinGap; wakes that arrive meanwhile are kept, not lost.
func omniWaitWake(wake <-chan struct{}, next, deadline time.Time, done <-chan struct{}, check func() bool) bool {
	var lastWakeProbe time.Time
	for {
		if !time.Now().Before(deadline) {
			return false
		}
		timer := time.NewTimer(time.Until(minTime(next, deadline)))
		select {
		case <-wake:
			timer.Stop()
			at := time.Now().Add(omniWakeDebounce)
			if floor := lastWakeProbe.Add(omniWakeMinGap); floor.After(at) {
				at = floor
			}
			hold := time.NewTimer(time.Until(minTime(at, deadline)))
			select {
			case <-hold.C:
			case <-done:
				hold.Stop()
				return false
			}
			lastWakeProbe = time.Now()
		case <-timer.C:
		case <-done:
			timer.Stop()
			return false
		}
		wake = omniWakeChan()
		if check() {
			return true
		}
		next = time.Now().Add(omniIdlePollStep)
	}
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
