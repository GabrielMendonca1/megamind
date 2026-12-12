//go:build testing

package megamind_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMegamindCollectionAliases(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	a.tool(t, token, "register_agent", map[string]any{
		"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Alias test"})
	devices, err := a.app.FindCollectionByNameOrId("mm_devices")
	require.NoError(t, err)
	rule := `@request.auth.id != ""`
	devices.ViewRule = &rule
	require.NoError(t, a.app.Save(devices))
	for _, query := range []string{"", "?filter=project%3D%27mainframe%27&expand=device&perPage=1"} {
		canonical := omniJSON(t, a.request("GET", "/api/collections/mm_agents/records"+query, a.token, nil), 200)
		if query != "" {
			items := canonical["items"].([]any)
			require.Len(t, items, 1)
			require.NotEmpty(t, items[0].(map[string]any)["expand"])
		}
		for _, prefix := range []string{"omni_", "arca_"} {
			path := "/api/collections/" + prefix + "agents/records" + query
			require.Equal(t, canonical, omniJSON(t, a.request("GET", path, a.token, nil), 200))
			unauth := a.request("GET", path, "", nil)
			current := a.request("GET", "/api/collections/mm_agents/records"+query, "", nil)
			require.Equal(t, current.Code, unauth.Code)
			require.JSONEq(t, current.Body.String(), unauth.Body.String())
		}
	}
	list := omniJSON(t, a.request("GET", "/api/collections/mm_agents/records", a.token, nil), 200)
	id := list["items"].([]any)[0].(map[string]any)["id"].(string)
	canonical := a.request("GET", "/api/collections/mm_agents/records/"+id, a.token, nil)
	for _, prefix := range []string{"omni_", "arca_"} {
		legacy := a.request("GET", "/api/collections/"+prefix+"agents/records/"+id, a.token, nil)
		require.Equal(t, canonical.Code, legacy.Code)
		var body map[string]any
		require.NoError(t, json.Unmarshal(legacy.Body.Bytes(), &body))
		require.Equal(t, "mm_agents", body["collectionName"])
		require.JSONEq(t, canonical.Body.String(), legacy.Body.String())
	}
}
