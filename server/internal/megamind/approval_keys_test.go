//go:build testing

package megamind_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

type chip struct {
	key    *ecdsa.PrivateKey
	public string
}

func newChip(t *testing.T) chip {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	raw, err := key.PublicKey.Bytes()
	require.NoError(t, err)
	return chip{key, base64.StdEncoding.EncodeToString(raw)}
}

func (k chip) signs(t *testing.T, device, id, digest string) string {
	sum := sha256.Sum256([]byte("megamind approval v1\nomni\n" + device + "\n" + id + "\n" + digest))
	sig, err := ecdsa.SignASN1(rand.Reader, k.key, sum[:])
	require.NoError(t, err)
	return base64.StdEncoding.EncodeToString(sig)
}

type waiting struct {
	Device      string
	ApprovalKey string `json:"approval_key"`
	Approvals   []struct{ ID, Digest, Command string }
}

func (c *workCase) waiting() (w waiting) {
	c.t.Helper()
	require.NoError(c.t, json.Unmarshal([]byte(c.workView("", 200)), &w))
	return w
}

func (c *workCase) decides(id string, body map[string]any) int {
	c.t.Helper()
	return c.request("POST", "/api/omni/person/approvals/"+id, c.credential, body).Code
}

func (c *workCase) trusts(form url.Values) int {
	c.t.Helper()
	return c.page(c.token, form).Code
}

// What approves in a terminal is the person's fingerprint, not the credential
// every Agent of theirs has.
func TestApprovalKey(t *testing.T) {
	c := newWorkCase(t)
	c.start(changes("Ship"))
	r := c.begun()["Ship"]
	c.secondAskMain(r)
	w := c.waiting()
	require.Len(t, w.Approvals, 1)
	id, digest := w.Approvals[0].ID, w.Approvals[0].Digest
	mine, forged := newChip(t), newChip(t)
	yes := func(k chip, id, digest string) int {
		return c.decides(id, map[string]any{"digest": digest, "approve": true, "signature": k.signs(t, w.Device, id, digest)})
	}
	require.Equal(t, 403, yes(mine, id, digest), "no key was let in")
	// The credential alone lets no key in: only the page, signed in, does.
	require.NotEqual(t, 303, c.page(c.credential, url.Values{"action": {"trust"}, "device": {w.Device}, "key": {forged.public}}).Code)
	require.Empty(t, c.waiting().ApprovalKey)
	require.NotEqual(t, 303, c.trusts(url.Values{"action": {"trust"}, "device": {w.Device}, "key": {"bm90IGEga2V5"}}))
	require.Equal(t, 303, c.trusts(url.Values{"action": {"trust"}, "device": {w.Device}, "key": {mine.public}}))
	require.Len(t, c.waiting().ApprovalKey, 14)

	require.Equal(t, 403, c.decides(id, map[string]any{"digest": digest, "approve": true}), "no signature")
	require.Equal(t, 403, yes(forged, id, digest))
	require.Equal(t, 403, c.decides(id, map[string]any{"digest": digest, "approve": true, "signature": mine.signs(t, "another-computer", id, digest)}))
	require.Equal(t, 409, yes(mine, id, "another version"), "a signature for something else")
	require.Equal(t, "open", c.state(id))
	require.Equal(t, 200, yes(mine, id, digest))
	require.Equal(t, "accepted", c.state(id))
	require.Equal(t, 409, yes(mine, id, digest), "the same yes twice")
}

func TestApprovalNoNeedsNoKey(t *testing.T) {
	c := newWorkCase(t)
	c.start(changes("Ship"))
	id := c.secondAskMain(c.begun()["Ship"])
	require.Equal(t, 200, c.decides(id, map[string]any{"digest": c.waiting().Approvals[0].Digest, "approve": false}))
	require.Equal(t, "declined", c.state(id))
}

// Another person's computer is never let in, and their key is worth nothing here.
func TestApprovalKeyOfAnother(t *testing.T) {
	c := newWorkCase(t)
	b := reviewPeer(c, "bob@example.com")
	c.start(changes("Ship"))
	id := c.secondAskMain(c.begun()["Ship"])
	w, k := c.waiting(), newChip(t)
	require.NotEqual(t, 303, b.trusts(url.Values{"action": {"trust"}, "device": {w.Device}, "key": {k.public}}))
	theirs := b.waiting()
	require.Empty(t, theirs.Approvals)
	require.Equal(t, 303, b.trusts(url.Values{"action": {"trust"}, "device": {theirs.Device}, "key": {k.public}}))
	require.Equal(t, 403, b.decides(id, map[string]any{"digest": w.Approvals[0].Digest, "approve": true, "signature": k.signs(t, theirs.Device, id, w.Approvals[0].Digest)}))
	require.Equal(t, "open", c.state(id))
}
