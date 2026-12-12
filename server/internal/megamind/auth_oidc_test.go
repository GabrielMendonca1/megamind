package megamind_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
)

func TestDirectoryBrowserOIDC(t *testing.T) {
	t.Setenv("MEGAMIND_API_PREFIX", "/api/registered")
	t.Setenv("MEGAMIND_ALLOW_LOCAL_HTTP", "1")
	a, key := directoryTestHub(t)
	directoryBody := `{"rev":1,"email":"oidc@example.com","name":"Member","role":"creator","state":"active"}`
	omniJSON(t, directorySigned(a, key, "PUT", "/api/registered/directory/members/"+directoryTestAccount, time.Now().Unix(), directoryBody, directoryBody), 200)
	user, err := a.app.FindAuthRecordByEmail("users", "oidc@example.com")
	require.NoError(t, err)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	var request url.Values
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := "http://" + r.Host
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]string{"issuer": origin, "authorization_endpoint": origin + "/authorize", "token_endpoint": origin + "/token", "jwks_uri": origin + "/jwks"})
		case "/jwks":
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{"kid": "test", "kty": "OKP", "crv": "Ed25519", "x": base64.RawURLEncoding.EncodeToString(pub)}}})
		case "/token":
			_ = r.ParseForm()
			hash := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
			if r.Method != "POST" || r.Form.Get("client_id") != "hub-omni" || r.Form.Get("redirect_uri") != request.Get("redirect_uri") || r.Header.Get("Authorization") != "" || r.Form.Has("client_secret") || base64.RawURLEncoding.EncodeToString(hash[:]) != request.Get("code_challenge") {
				w.WriteHeader(400)
				return
			}
			nonce := request.Get("nonce")
			if r.Form.Get("code") == "bad-nonce" {
				nonce = "wrong"
			}
			token := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{"iss": origin, "sub": directoryTestAccount, "aud": "hub-omni", "azp": "hub-omni", "nonce": nonce, "exp": time.Now().Add(time.Minute).Unix(), "email": a.user.Email()})
			token.Header["kid"] = "test"
			signed, _ := token.SignedString(priv)
			_ = json.NewEncoder(w).Encode(map[string]string{"id_token": signed})
		}
	}))
	defer site.Close()
	t.Setenv("MEGAMIND_SITE_ISSUER", "")
	t.Setenv("MEGAMIND_DIRECTORY_URL", site.URL)
	path := "/api/registered/auth/oidc/"
	t.Setenv("MEGAMIND_ACCOUNT_LOGIN", "0")
	require.Equal(t, 404, a.request("GET", path+"start", "", nil).Code)
	t.Setenv("MEGAMIND_ACCOUNT_LOGIN", "1")
	start := a.request("GET", path+"start", "", nil)
	require.Equal(t, 302, start.Code, start.Body.String())
	authorize, err := url.Parse(start.Header().Get("Location"))
	require.NoError(t, err)
	request = authorize.Query()
	require.Equal(t, "https://mainframe.example"+path+"callback", request.Get("redirect_uri"))
	require.Equal(t, "S256", request.Get("code_challenge_method"))
	cookies := start.Result().Cookies()
	require.Len(t, cookies, 1)
	require.True(t, cookies[0].HttpOnly && cookies[0].Secure)
	callback := func(state, code string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "https://mainframe.example"+path+"callback?"+(url.Values{"state": {state}, "code": {code}}).Encode(), nil)
		r.AddCookie(cookies[0])
		w := httptest.NewRecorder()
		a.mux.ServeHTTP(w, r)
		return w
	}
	require.Equal(t, 401, callback("bad-state", "valid").Code)
	require.Equal(t, 401, callback(request.Get("state"), "bad-nonce").Code)
	result := callback(request.Get("state"), "valid")
	require.Equal(t, 200, result.Code, result.Body.String())
	require.Contains(t, result.Body.String(), "pocketbase_auth")
	require.Contains(t, result.Body.String(), user.Id)
	require.NotContains(t, result.Body.String(), a.user.Id)
}
