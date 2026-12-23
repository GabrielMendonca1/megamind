package fake

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
)

// Releases is the site's mm release files (server/internal/account/releases.go):
// /mm/latest and /mm/<version>/<file>, signed like node/release.sh does, with
// a key made for the test. It is plain HTTP on 127.0.0.1, the only test
// origin a testing build of mm accepts.
type Releases struct {
	*httptest.Server
	Key *rsa.PrivateKey

	mu     sync.Mutex
	latest string
	files  map[string][]byte // "<version>/<name>"
	gets   map[string]int
	// MinMM is sent as Megamind-Min-Mm on every answer when set.
	MinMM string
}

// NewReleases starts an empty release server.
func NewReleases() *Releases {
	key, err := rsa.GenerateKey(rand.Reader, 3072)
	if err != nil {
		panic(err)
	}
	r := &Releases{Key: key, files: map[string][]byte{}, gets: map[string]int{}}
	r.Server = httptest.NewServer(http.HandlerFunc(r.serve))
	return r
}

func (r *Releases) serve(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gets[req.URL.Path]++
	if r.MinMM != "" {
		w.Header().Set("Megamind-Min-Mm", r.MinMM)
	}
	if req.URL.Path == "/mm/latest" && r.latest != "" {
		fmt.Fprintln(w, r.latest)
		return
	}
	if data, ok := r.files[strings.TrimPrefix(req.URL.Path, "/mm/")]; ok && strings.HasPrefix(req.URL.Path, "/mm/") {
		_, _ = w.Write(data)
		return
	}
	http.NotFound(w, req)
}

// PublicKeyPEM is the PEM the testing build reads from MM_TEST_PUBLIC_KEY.
func (r *Releases) PublicKeyPEM() []byte {
	der, _ := x509.MarshalPKIXPublicKey(&r.Key.PublicKey)
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
}

// Sums renders a SHA256SUMS like release.sh.
func Sums(version, channel string, bins map[string][]byte) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "version %s\nchannel %s\n", version, channel)
	names := make([]string, 0, len(bins))
	for name := range bins {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		sum := sha256.Sum256(bins[name])
		fmt.Fprintf(&b, "%s  %s\n", hex.EncodeToString(sum[:]), name)
	}
	return []byte(b.String())
}

// Sign is SHA256SUMS.sig for sums: RSA PKCS#1 v1.5 over SHA-256.
func Sign(key *rsa.PrivateKey, sums []byte) []byte {
	digest := sha256.Sum256(sums)
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		panic(err)
	}
	return sig
}

// Publish stores a signed release and points /mm/latest at it.
func (r *Releases) Publish(version, channel string, bins map[string][]byte) {
	sums := Sums(version, channel, bins)
	r.mu.Lock()
	defer r.mu.Unlock()
	for name, data := range bins {
		r.files[version+"/"+name] = data
	}
	r.files[version+"/SHA256SUMS"] = sums
	r.files[version+"/SHA256SUMS.sig"] = Sign(r.Key, sums)
	r.latest = version
}

// Put replaces one file of a release (to tamper with it).
func (r *Releases) Put(version, name string, data []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.files[version+"/"+name] = data
}

// SetLatest points /mm/latest at version.
func (r *Releases) SetLatest(version string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.latest = version
}

// Gets counts requests for a path.
func (r *Releases) Gets(path string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.gets[path]
}
