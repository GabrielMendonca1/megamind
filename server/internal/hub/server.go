package hub

import (
	"encoding/json"
	"html"
	"io/fs"
	"net/http"
	"net/url"
	"strings"

	"github.com/henrygd/beszel"
	"github.com/henrygd/beszel/internal/hub/utils"
	"github.com/henrygd/beszel/internal/megamind"
	"github.com/henrygd/beszel/internal/site"
	"github.com/pocketbase/pocketbase/core"
)

// PublicAppInfo defines the structure of the public app information that will be injected into the HTML
type PublicAppInfo struct {
	BASE_PATH           string
	HUB_VERSION         string
	HUB_URL             string
	OAUTH_DISABLE_POPUP bool `json:"OAUTH_DISABLE_POPUP,omitempty"`
	EMAIL_CODE_LOGIN    bool `json:"EMAIL_CODE_LOGIN,omitempty"`
	MEGAMIND            struct {
		Tenant    string `json:"tenant"`
		Name      string `json:"name"`
		APIPrefix string `json:"apiPrefix"`
	}
}

// modifyIndexHTML injects the public app information into the index.html content
func modifyIndexHTML(hub *Hub, indexHTML []byte) string {
	info := getPublicAppInfo(hub)
	content, err := json.Marshal(info)
	if err != nil {
		return string(indexHTML)
	}
	htmlContent := strings.ReplaceAll(string(indexHTML), "./", info.BASE_PATH)
	htmlContent = strings.ReplaceAll(htmlContent, "{brandName}", html.EscapeString(info.MEGAMIND.Name))
	return strings.Replace(htmlContent, "\"{info}\"", string(content), 1)
}

func getPublicAppInfo(hub *Hub) PublicAppInfo {
	parsedURL, _ := url.Parse(hub.appURL)
	info := PublicAppInfo{
		BASE_PATH:   strings.TrimSuffix(parsedURL.Path, "/") + "/",
		HUB_VERSION: beszel.Version,
		HUB_URL:     hub.appURL,
	}
	if val, _ := utils.GetEnv("OAUTH_DISABLE_POPUP"); val == "true" {
		info.OAUTH_DISABLE_POPUP = true
	}
	info.EMAIL_CODE_LOGIN = omniEmailCodeLoginEnabled()
	info.MEGAMIND.Tenant = omniChatChannel()
	info.MEGAMIND.Name = companyName()
	info.MEGAMIND.APIPrefix = megamind.APIPrefix()
	return info
}

func registerBrandRoutes(se *core.ServeEvent) {
	tenant := "omni"
	if megamind.Tenant() == "arca" {
		tenant = "arca"
	}
	for file, contentType := range map[string]string{
		"icon.svg":      "image/svg+xml",
		"icon.png":      "image/png",
		"manifest.json": "application/manifest+json",
	} {
		se.Router.GET("/static/"+file, func(e *core.RequestEvent) error {
			content, err := fs.ReadFile(site.DistDirFS, "static/brand/"+tenant+"/"+file)
			if err != nil {
				return err
			}
			e.Response.Header().Set("Cache-Control", "no-store")
			return e.Blob(http.StatusOK, contentType, content)
		})
	}
}
