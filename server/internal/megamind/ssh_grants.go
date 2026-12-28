package megamind

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"golang.org/x/crypto/ssh"
)

const sshIssuerDir = "ssh-issuer"

// A downloadable PocketBase snapshot is not a key backup. Never package
// the live key (or a first-use temporary) and never install a key on restore.
// Publish a complete seed atomically without ever overwriting another issuer's key.
func hubSSHCA(dir string) (ssh.Signer, error) {
	dir = filepath.Join(dir, sshIssuerDir)
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	di, err := os.Lstat(dir)
	if err != nil || !di.IsDir() || di.Mode().Perm() != 0700 {
		return nil, errors.New("unsafe SSH issuer directory")
	}
	path := filepath.Join(dir, "ssh-user-ca.seed")
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		_, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		f, err := os.CreateTemp(dir, ".ssh-user-ca-*")
		if err != nil {
			return nil, err
		}
		defer os.Remove(f.Name())
		_, err = f.Write(key.Seed())
		if err == nil {
			err = f.Sync()
		}
		closeErr := f.Close()
		if err != nil {
			return nil, err
		}
		if closeErr != nil {
			return nil, closeErr
		}
		if err = os.Link(f.Name(), path); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		info, err = os.Lstat(path)
		if err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() != ed25519.SeedSize {
		return nil, errors.New("invalid SSH issuer file")
	}
	seed, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(seed) != ed25519.SeedSize {
		return nil, errors.New("invalid SSH issuer seed")
	}
	return ssh.NewSignerFromKey(ed25519.NewKeyFromSeed(seed))
}

func omniSSHCAPublic(e *core.RequestEvent) error {
	ca, err := hubSSHCA(e.App.DataDir())
	if err != nil {
		return omniError(e, "upstream_unavailable")
	}
	return e.JSON(200, map[string]string{"public_key": strings.TrimSpace(string(ssh.MarshalAuthorizedKey(ca.PublicKey())))})
}

var sshGrantTarget = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
var sshGrantLimits = newOmniDevices()

func omniSSHGrant(e *core.RequestEvent) error {
	if !sshGrantLimits.public.rate(e, []string{"ssh-cert-ip:" + omniIP(e)}, []int{120}) {
		return omniError(e, "rate_limited")
	}
	// Known before what it sends is read; the transaction below decides.
	if _, _, f := omniDeviceUser(e); f != nil {
		return omniWriteError(e, f)
	}
	var input struct {
		Target  string `json:"target"`
		Session string `json:"session_id"`
	}
	if omniDecode(e, &input) != nil || !sshGrantTarget.MatchString(input.Target) || input.Session == "" {
		return omniError(e, "invalid_request")
	}
	var cert *ssh.Certificate
	err := e.App.RunInTransaction(func(tx core.App) error {
		req := &core.RequestEvent{App: tx}
		req.Request = e.Request
		user, device, f := omniDeviceUser(req)
		if f != nil {
			return f
		}
		role := user.GetString("role")
		if role != "admin" && role != "user" {
			return omniFail("forbidden")
		}
		if !sshGrantLimits.rate(e, []string{"ssh-cert:" + device.Id}, []int{20}) {
			return omniFail("rate_limited")
		}
		var policy map[string]map[string][]string
		if raw := env(e.App, "SSH_GRANTS"); raw != "" && json.Unmarshal([]byte(raw), &policy) != nil {
			return omniFail("upstream_unavailable")
		}
		if !slices.Contains(policy[input.Target][role], device.Id) {
			return omniFail("forbidden")
		}
		now := time.Now()
		agent, err := tx.FindFirstRecordByFilter("mm_agents", "session_id={:s} && owner={:o} && device={:d}", dbx.Params{"s": input.Session, "o": user.Id, "d": device.Id})
		if err != nil || agent.GetBool("hidden") || omniSessionStatus(agent, now) == "closed" {
			return omniFail("forbidden")
		}
		key := omniParseSSHKey(device.GetString("ssh_public_key"))
		if key == nil {
			return omniFail("invalid_request")
		}
		ttl := 600
		if v := env(e.App, "SSH_GRANT_SECONDS"); v != "" {
			ttl, err = strconv.Atoi(v)
			if err != nil || ttl < 1 || ttl > 600 {
				return omniFail("upstream_unavailable")
			}
		}
		ca, err := hubSSHCA(tx.DataDir())
		if err != nil {
			return err
		}
		principal := "mm:" + input.Target + ":" + role
		expires := min(now.Unix()+int64(ttl), device.GetDateTime("expires_at").Time().Unix())
		if expires <= now.Unix() {
			return omniFail("unauthenticated")
		}
		cert = &ssh.Certificate{
			Key: key, CertType: ssh.UserCert,
			KeyId:           device.Id + ":" + user.Id + ":" + agent.GetString("session_id"),
			ValidPrincipals: []string{principal}, ValidAfter: uint64(now.Unix()), ValidBefore: uint64(expires),
		}
		cert.Serial, err = recordSSHIssue(tx, dbx.Params{
			"d": device.Id, "o": user.Id, "s": agent.GetString("session_id"), "a": agent.Id,
			"p": principal, "k": ssh.FingerprintSHA256(key), "ca": ssh.FingerprintSHA256(ca.PublicKey()),
			"i": now.Unix(), "e": expires,
		})
		if err != nil {
			return err
		}
		return cert.SignCert(rand.Reader, ca)
	})
	if err != nil {
		return omniDBError(e, err)
	}
	e.Response.Header().Set("Cache-Control", "no-store")
	return e.JSON(200, map[string]any{"certificate": strings.TrimSpace(string(ssh.MarshalAuthorizedKey(cert))), "serial": cert.Serial, "expires_unix": cert.ValidBefore})
}

// Allocation and audit are one insert. Failed signatures roll back the insert;
// a failed commit never returns the certificate.
func recordSSHIssue(tx core.App, params dbx.Params) (uint64, error) {
	_, err := tx.DB().NewQuery(`CREATE TABLE IF NOT EXISTS mm_ssh_issues (
    serial INTEGER PRIMARY KEY AUTOINCREMENT, device TEXT NOT NULL, owner TEXT NOT NULL,
    session TEXT NOT NULL, agent TEXT NOT NULL, principal TEXT NOT NULL,
    key_fp TEXT NOT NULL, ca_fp TEXT NOT NULL, issued INTEGER NOT NULL, expires INTEGER NOT NULL
 )`).Execute()
	if err != nil {
		return 0, err
	}
	row, err := tx.DB().NewQuery(`INSERT INTO mm_ssh_issues
    (device,owner,session,agent,principal,key_fp,ca_fp,issued,expires)
    VALUES({:d},{:o},{:s},{:a},{:p},{:k},{:ca},{:i},{:e})`).Bind(params).Execute()
	if err != nil {
		return 0, err
	}
	serial, err := row.LastInsertId()
	return uint64(serial), err
}
