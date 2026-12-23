package megamind

import (
	"time"

	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strings"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"golang.org/x/crypto/ssh"
)

func omniParseSSHKey(publicKey string) ssh.PublicKey {
	if len(publicKey) > 1024 || strings.ContainsAny(publicKey, "\r\n") {
		return nil
	}
	fields := strings.Fields(publicKey)
	if len(fields) < 2 || (fields[0] != ssh.KeyAlgoED25519 && fields[0] != ssh.KeyAlgoRSA) {
		return nil
	}
	key, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(publicKey))
	if err != nil || len(options) != 0 || len(rest) != 0 || key.Type() != fields[0] {
		return nil
	}
	return key
}

var omniSSHKeyWrites = newOmniDevices()

const omniSSHKeyDeviceLimit = 20

func omniDeviceSSHKey(e *core.RequestEvent) error {
	// Counted before authentication, so it lives in the public bucket and
	// cannot crowd out the per-device windows in the authenticated one.
	if !omniSSHKeyWrites.public.rate(e, []string{"ssh-key-ip:" + omniIP(e)}, []int{60}) {
		return omniError(e, "rate_limited")
	}
	fingerprint := ""
	conflict := false
	err := e.App.RunInTransaction(func(tx core.App) error {
		request := &core.RequestEvent{App: tx}
		request.Request = e.Request
		user, device, f := omniDeviceUser(request)
		if f != nil {
			return f
		}
		if user.GetString("role") == "readonly" {
			return omniFail("forbidden")
		}
		if !omniSSHKeyWrites.rate(e, []string{"ssh-key-device:" + device.Id}, []int{omniSSHKeyDeviceLimit}) {
			return omniFail("rate_limited")
		}
		publicKey := ""
		if e.Request.Method == http.MethodPut {
			var input struct {
				PublicKey string `json:"public_key"`
				Rotate    bool   `json:"rotate"`
			}
			if omniDecode(e, &input) != nil {
				return omniFail("invalid_request")
			}
			key := omniParseSSHKey(input.PublicKey)
			if key == nil {
				return omniFail("invalid_request")
			}
			fingerprint = ssh.FingerprintSHA256(key)
			if stored := device.GetString("ssh_public_key"); stored != "" {
				current := omniParseSSHKey(stored)
				if current != nil && current.Type() == key.Type() && bytes.Equal(current.Marshal(), key.Marshal()) {
					return nil
				}
				if !input.Rotate {
					conflict = true
					fingerprint = ""
					if current != nil {
						fingerprint = ssh.FingerprintSHA256(current)
					}
					return nil
				}
			}
			publicKey = strings.TrimSpace(input.PublicKey)
		}
		device.Set("ssh_public_key", publicKey)
		return tx.Save(device)
	})
	if err != nil {
		return omniDBError(e, err)
	}
	if conflict {
		return e.JSON(http.StatusConflict, map[string]any{
			"error": &omniFailure{Code: "ssh_key_exists", Message: "This device already has an SSH key.",
				Detail: map[string]string{"fingerprint": fingerprint}},
			"fingerprint": fingerprint,
		})
	}
	return e.JSON(http.StatusOK, map[string]any{"ok": true, "fingerprint": fingerprint})
}

func omniDeviceSSHProfile(e *core.RequestEvent) error {
	user, _, f := omniDeviceUser(e)
	if f != nil {
		return omniWriteError(e, f)
	}
	role := "unknown"
	if access := omniOrgAccess(e.App, user.Id); access != nil && strings.EqualFold(access.GetString("github_login"), user.GetString("github_login")) {
		role = access.GetString("org_role")
	}
	return e.JSON(http.StatusOK, map[string]any{
		"org": GitHubOrg(e.App), "ssh_host": SSHHost(e.App),
		"user": strings.ToLower(user.GetString("github_login")), "org_role": role,
		"ssh_key_put": "non_destructive",
	})
}

type omniSSHDeviceKey struct {
	PublicKey   string `json:"public_key"`
	Fingerprint string `json:"fingerprint"`
	DeviceLabel string `json:"device_label"`
	DeviceID    string `json:"device_id"`
}

type omniSSHOwner struct {
	Login  string             `json:"login"`
	User   string             `json:"user"`
	Handle string             `json:"handle"`
	Keys   []omniSSHDeviceKey `json:"keys"`
}

// vmMembers: every active member operates the company's VMs. Off, only the
// owners of its GitHub organization do (SSH keys) and the people listed in
// MEGAMIND_VM_OPERATORS_JSON. It widens who can log in to a machine, so an operator turns it on.
func vmMembers(app core.App) bool { return env(app, "VM_MEMBERS") == "1" }

func omniOwnersSSHKeys(e *core.RequestEvent) error {
	token := env(e.App, "OWNERS_SYNC_TOKEN")
	if token == "" {
		return omniError(e, "not_found")
	}
	header := e.Request.Header.Get("Authorization")
	expected := sha256.Sum256([]byte(token))
	candidate := sha256.Sum256([]byte(strings.TrimPrefix(header, "Bearer ")))
	if subtle.ConstantTimeCompare(expected[:], candidate[:]) != 1 || !strings.HasPrefix(header, "Bearer ") {
		return omniError(e, "unauthenticated")
	}
	everyone := vmMembers(e.App)
	table, filter := "mm_org_access", "org_role = 'owner'"
	if everyone {
		table, filter = "mm_members", "state = 'active'"
	}
	access, err := e.App.FindRecordsByFilter(table, filter, "user", 0, 0)
	if err != nil {
		return omniError(e, "upstream_unavailable")
	}
	if !everyone {
		ttl, err := omniOrgAccessSSHTTL(e.App)
		if err != nil {
			return omniError(e, "upstream_unavailable")
		}
		now := time.Now()
		for _, record := range access {
			if !omniOrgAccessOwnersFresh(record, now, ttl) {
				return omniError(e, "upstream_unavailable")
			}
		}
	}
	handles := omniChatHandleIndex(e.App, omniChatDirectoryUsers(e.App))
	owners := []omniSSHOwner{}
	for _, record := range access {
		user, err := e.App.FindRecordById("users", record.GetString("user"))
		if err != nil {
			return omniError(e, "upstream_unavailable")
		}
		if memberCheck(e.App, user.Id) != nil {
			continue
		}
		login := user.GetString("github_login")
		if !everyone && (login == "" || !strings.EqualFold(login, record.GetString("github_login"))) {
			continue
		}
		if everyone && login == "" {
			login = "mm-" + strings.ToLower(user.Id)
		}
		devices, err := e.App.FindRecordsByFilter("mm_devices", "owner = {:owner}", "id", 0, 0, dbx.Params{"owner": user.Id})
		if err != nil {
			return omniError(e, "upstream_unavailable")
		}
		owner := omniSSHOwner{Login: login, User: strings.ToLower(login), Handle: handles[user.Id], Keys: []omniSSHDeviceKey{}}
		for _, device := range devices {
			if !omniDeviceAllows(device, "") || omniDeviceStatus(device) != "active" {
				continue
			}
			publicKey := device.GetString("ssh_public_key")
			if key := omniParseSSHKey(publicKey); key != nil {
				owner.Keys = append(owner.Keys, omniSSHDeviceKey{PublicKey: publicKey, Fingerprint: ssh.FingerprintSHA256(key), DeviceLabel: device.GetString("label"), DeviceID: device.Id})
			}
		}
		owners = append(owners, owner)
	}
	return e.JSON(http.StatusOK, map[string]any{"org": GitHubOrg(e.App), "hosts": map[string]string{"ssh_host": SSHHost(e.App)}, "owners": owners, "directory_enforced": everyone})
}
