//go:build testing

package megamind_test

import (
	"archive/zip"
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

func TestDeviceSSHGrants(t *testing.T) {
	a := newOmniTestAPI(t)
	token, id := a.enroll(t)
	foreign, _ := a.enroll(t)
	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "label": "Grant session"})
	omniHello(t, a, foreign, map[string]any{"session_id": sessionTwo, "label": "Other session"})
	_, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	device, err := ssh.NewSignerFromKey(private)
	require.NoError(t, err)
	require.Equal(t, 200, a.request("PUT", "/api/omni/devices/ssh-key", token, map[string]any{"public_key": strings.TrimSpace(string(ssh.MarshalAuthorizedKey(device.PublicKey())))}).Code)
	ca := omniJSON(t, a.request("GET", "/api/omni/devices/ssh-ca", "", nil), 200)["public_key"].(string)
	info, err := os.Stat(filepath.Join(a.app.DataDir(), "ssh-issuer", "ssh-user-ca.seed"))
	require.NoError(t, err)
	require.EqualValues(t, 0600, info.Mode().Perm())
	require.NoError(t, a.app.CreateBackup(t.Context(), "test-ssh.zip"))
	archive, err := zip.OpenReader(filepath.Join(a.app.DataDir(), "backups", "test-ssh.zip"))
	require.NoError(t, err)
	defer archive.Close()
	for _, f := range archive.File {
		require.False(t, strings.HasPrefix(f.Name, "ssh-issuer"))
	}
	t.Setenv("MEGAMIND_SSH_GRANTS", fmt.Sprintf(`{"fixture":{"user":[%q]}}`, id))
	t.Setenv("MEGAMIND_SSH_GRANT_SECONDS", "")
	issue := func(bearer, target, session string, status int) map[string]any {
		t.Helper()
		r := a.request("POST", "/api/omni/devices/ssh-cert", bearer, map[string]any{"session_id": session, "target": target})
		require.Equal(t, status, r.Code)
		var obj map[string]any
		require.NoError(t, json.Unmarshal(r.Body.Bytes(), &obj))
		return obj
	}
	issue("", "fixture", sessionOne, 401)
	issue(a.token, "fixture", sessionOne, 401)
	issue(token, "wrong", sessionOne, 403)
	issue(foreign, "fixture", sessionTwo, 403)
	issue(token, "fixture", sessionTwo, 403)
	var dial func(ssh.Signer) error
	if os.Getenv("MM_TEST_SSHD") == "1" {
		dial = throwawaySSHD(t, ca)
		require.ErrorContains(t, dial(device), "unable to authenticate")
		t.Setenv("MEGAMIND_SSH_GRANT_SECONDS", "6")
	}
	first := issue(token, "fixture", sessionOne, 200)
	second := issue(token, "fixture", sessionOne, 200)
	require.Greater(t, second["serial"].(float64), first["serial"].(float64))
	encoded := first["certificate"].(string)
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(encoded))
	require.NoError(t, err)
	cert := key.(*ssh.Certificate)
	require.Equal(t, []string{"mm:fixture:user"}, cert.ValidPrincipals)
	require.Equal(t, id+":"+a.user.Id+":"+sessionOne, cert.KeyId)
	require.True(t, bytes.Equal(cert.Key.Marshal(), device.PublicKey().Marshal()))
	require.True(t, ca == strings.TrimSpace(string(ssh.MarshalAuthorizedKey(cert.SignatureKey))))
	require.Empty(t, cert.Extensions)
	var count int
	require.NoError(t, a.app.DB().NewQuery(`SELECT COUNT(*) FROM mm_ssh_issues WHERE agent != '' AND expires>issued`).Row(&count))
	require.Equal(t, 2, count)
	record, err := a.app.FindRecordById("mm_devices", id)
	require.NoError(t, err)
	record.Set("expires_at", time.Now().Add(-time.Minute))
	require.NoError(t, a.app.Save(record))
	issue(token, "fixture", sessionOne, 401)
	record.Set("expires_at", time.Now().Add(time.Hour))
	record.Set("revoked_at", time.Now())
	require.NoError(t, a.app.Save(record))
	issue(token, "fixture", sessionOne, 401)
	if dial != nil {
		command := exec.Command("ssh-keygen", "-L", "-f", "-")
		command.Stdin = strings.NewReader(encoded + "\n")
		out, err := command.Output()
		require.NoError(t, err)
		require.True(t, bytes.Contains(out, []byte("mm:fixture:user")))
		signer, err := ssh.NewCertSigner(cert, device)
		require.NoError(t, err)
		require.NoError(t, dial(signer))
		time.Sleep(time.Until(time.Unix(int64(cert.ValidBefore)+1, 0)))
		require.ErrorContains(t, dial(signer), "unable to authenticate")
	} else {
		require.EqualValues(t, 600, cert.ValidBefore-cert.ValidAfter)
	}
}

// Opt-in, only a disposable local Docker context. No host credentials or mounts.
func throwawaySSHD(t *testing.T, ca string) func(ssh.Signer) error {
	t.Helper()
	run := func(stdin string, args ...string) string {
		t.Helper()
		c := exec.Command("docker", args...)
		c.Stdin = strings.NewReader(stdin)
		out, err := c.Output()
		require.NoError(t, err)
		return strings.TrimSpace(string(out))
	}
	id := run("", "run", "--rm", "-d", "-p", "127.0.0.1::2222", "--entrypoint", "sleep", "lts-access-sshd-fixture", "120")
	t.Cleanup(func() { exec.Command("docker", "rm", "-f", id).Run() })
	host := run(ca+"\n", "exec", "-i", id, "sh", "-ec", `
cat >/etc/ssh/mm-ca.pub
ssh-keygen -q -A
adduser -D granttest
passwd -d granttest >/dev/null
echo mm:fixture:user >/etc/ssh/mm-principals
/usr/sbin/sshd -f /dev/null -p 2222 -o HostKey=/etc/ssh/ssh_host_ed25519_key \
    -o PasswordAuthentication=no -o KbdInteractiveAuthentication=no -o AuthorizedKeysFile=none \
    -o TrustedUserCAKeys=/etc/ssh/mm-ca.pub -o AuthorizedPrincipalsFile=/etc/ssh/mm-principals \
    -o AllowUsers=granttest
cat /etc/ssh/ssh_host_ed25519_key.pub`)
	hostKey, _, _, _, err := ssh.ParseAuthorizedKey([]byte(host))
	require.NoError(t, err)
	addr := run("", "port", id, "2222/tcp")
	ip, _, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1", ip)
	return func(signer ssh.Signer) error {
		c, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{User: "granttest", Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, HostKeyCallback: ssh.FixedHostKey(hostKey), Timeout: 3 * time.Second})
		if err != nil {
			return err
		}
		defer c.Close()
		s, err := c.NewSession()
		if err != nil {
			return err
		}
		defer s.Close()
		return s.Run("true")
	}
}
