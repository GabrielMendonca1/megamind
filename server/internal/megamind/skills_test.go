//go:build testing

package megamind_test

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSkillsAuthenticatedCatalog(t *testing.T) {
	a := newOmniTestAPI(t)
	mine, _ := a.enroll(t)
	other := newOmniTestAPI(t)
	foreign, _ := other.enroll(t)
	dir := t.TempDir()
	t.Setenv("MEGAMIND_SKILLS_DIR", dir)
	skill := filepath.Join(dir, "sample")
	require.NoError(t, os.MkdirAll(filepath.Join(skill, "references"), 0755))
	write := func(name, data string) {
		require.NoError(t, os.WriteFile(filepath.Join(skill, name), []byte(data), 0600))
	}
	md := "---\r\nname: sample\r\ndescription: Test catalog\r\nmetadata:\r\n  tag: example\r\n---\r\n✓\r\n"
	support := "references/file #%.bin"
	write("SKILL.md", md)
	write(support, "\xff\x01")
	write("not-served", "excluded")
	write(".skillignore", "not-served\n")
	write("references/MyLOGINS.md", "excluded")
	require.NoError(t, os.Symlink(filepath.Join(dir, "outside"), filepath.Join(skill, "link")))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "outside"), []byte("excluded"), 0600))
	require.NoError(t, os.Symlink(skill, filepath.Join(dir, "alias")))
	const uri = "skill://sample/SKILL.md"
	call := func(method, target string) map[string]any {
		t.Helper()
		return omniJSON(t, a.request("POST", "/api/omni/mcp", mine, omniRPCBody(method, map[string]any{"uri": target})), 200)
	}
	for _, method := range []string{"skills/list", "resources/list", "skills/get", "resources/read"} {
		for _, token := range []string{"", foreign} {
			r := a.request("POST", "/api/omni/mcp", token, omniRPCBody(method, map[string]any{"uri": uri}))
			require.Equal(t, 401, r.Code)
			require.NotContains(t, r.Body.String(), "Test catalog")
		}
	}
	get := call("skills/get", uri)["result"].(map[string]any)["skill"]
	result := call("skills/list", "")["result"].(map[string]any)
	require.Equal(t, []any{get}, result["skills"])
	require.Equal(t, "complete", result["resultType"])
	entry := get.(map[string]any)
	require.Equal(t, map[string]any{"tag": "example"}, entry["frontmatter"].(map[string]any)["metadata"])
	files := entry["resources"].([]any)
	require.Len(t, files, 2)
	for _, v := range files {
		f := v.(map[string]any)
		u := f["uri"].(string)
		res := call("resources/read", u)["result"].(map[string]any)["contents"].([]any)[0].(map[string]any)
		require.Equal(t, u, res["uri"])
		var data []byte
		if u == uri {
			data = []byte(res["text"].(string))
			require.Equal(t, md, string(data))
		} else {
			var err error
			data, err = base64.StdEncoding.DecodeString(res["blob"].(string))
			require.NoError(t, err)
			require.Equal(t, []byte{255, 1}, data)
		}
		require.Equal(t, float64(len(data)), f["size"])
		require.Equal(t, fmt.Sprintf("sha256:%x", sha256.Sum256(data)), f["digest"])
	}
	for _, bad := range []string{"sample/../outside", "sample/%2e%2e/outside", "sample/link", "sample/references/MyLOGINS.md", "sample/not-served", "sample/.skillignore", "alias/SKILL.md"} {
		require.Equal(t, float64(-32602), call("resources/read", "skill://"+bad)["error"].(map[string]any)["code"])
	}
	write("SKILL.md", md+"Edited")
	require.NotEqual(t, get, call("skills/get", uri)["result"].(map[string]any)["skill"])
}
