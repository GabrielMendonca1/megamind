package megamind

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/pocketbase/pocketbase/core"
)

// Hits per old tool name (omniMCPAliases), kept in the data directory so a
// restart does not reset the 7-day count. /api/health shows them.
type omniAliasHit struct {
	Hits int64     `json:"hits"`
	Last time.Time `json:"last"`
}

var omniAliasHits = struct {
	sync.Mutex
	loaded bool
	dir    string
	Since  time.Time                `json:"since"`
	Names  map[string]*omniAliasHit `json:"names"`
	saved  time.Time
}{}

const omniAliasHitsFile = "mcp_alias_hits.json"

func omniAliasLoad(app core.App) {
	if omniAliasHits.loaded && omniAliasHits.dir == app.DataDir() {
		return
	}
	omniAliasHits.loaded, omniAliasHits.dir = true, app.DataDir()
	omniAliasHits.Since, omniAliasHits.Names = time.Now().UTC(), map[string]*omniAliasHit{}
	var stored struct {
		Since time.Time                `json:"since"`
		Names map[string]*omniAliasHit `json:"names"`
	}
	if b, err := os.ReadFile(filepath.Join(app.DataDir(), omniAliasHitsFile)); err == nil && json.Unmarshal(b, &stored) == nil && stored.Names != nil {
		omniAliasHits.Since, omniAliasHits.Names = stored.Since, stored.Names
	}
}

// omniMCPAliasHit counts one call by an old name; the file is written at
// most once a minute.
func omniMCPAliasHit(app core.App, name string) {
	omniAliasHits.Lock()
	defer omniAliasHits.Unlock()
	omniAliasLoad(app)
	hit := omniAliasHits.Names[name]
	if hit == nil {
		hit = &omniAliasHit{}
		omniAliasHits.Names[name] = hit
	}
	hit.Hits++
	hit.Last = time.Now().UTC()
	if time.Since(omniAliasHits.saved) >= time.Minute {
		omniAliasHits.saved = time.Now()
		b, _ := json.Marshal(map[string]any{"since": omniAliasHits.Since, "names": omniAliasHits.Names})
		_ = os.WriteFile(filepath.Join(app.DataDir(), omniAliasHitsFile), b, 0o600)
	}
}

// omniAliasReport is the /api/health view: hits per old name since the
// first count, and every old name still served.
func omniAliasReport(app core.App) map[string]any {
	omniAliasHits.Lock()
	defer omniAliasHits.Unlock()
	omniAliasLoad(app)
	names := map[string]any{}
	for name := range omniMCPAliases {
		entry := map[string]any{"hits": int64(0)}
		if hit := omniAliasHits.Names[name]; hit != nil {
			entry["hits"], entry["last"] = hit.Hits, hit.Last
		}
		names[name] = entry
	}
	return map[string]any{"since": omniAliasHits.Since, "names": names}
}
