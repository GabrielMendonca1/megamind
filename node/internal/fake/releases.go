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

// Releases answers like the releases of a GitHub repository: "latest" redirects
// to the version, and every file to a second host. The files are signed like
// node/release.sh does, with a key made for the test.
type Releases struct {
	*httptest.Server
	Key  *rsa.PrivateKey
	host *httptest.Server // where the files are

	mu     sync.Mutex
	latest string
	files  map[string][]byte // "<version>/<name>"
	gets   map[string]int
}

// NewReleases starts an empty release server.
func NewReleases() *Releases {
	key, err := rsa.GenerateKey(rand.Reader, 3072)
	if err != nil {
		panic(err)
	}
	r := &Releases{Key: key, files: map[string][]byte{}, gets: map[string]int{}}
	r.host = httptest.NewTLSServer(http.HandlerFunc(r.serve))
	r.Server = httptest.NewTLSServer(http.HandlerFunc(r.redirect))
	return r
}

// Origin is the releases address mm is given.
func (r *Releases) Origin() string { return r.URL + "/releases" }

// Close stops both hosts.
func (r *Releases) Close() {
	r.Server.Close()
	r.host.Close()
}

func (r *Releases) redirect(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	latest := r.latest
	r.mu.Unlock()
	if name, ok := strings.CutPrefix(req.URL.Path, "/releases/latest/download/"); ok && latest != "" {
		http.Redirect(w, req, r.Origin()+"/download/v"+latest+"/"+name, http.StatusFound)
	} else if file, ok := strings.CutPrefix(req.URL.Path, "/releases/download/v"); ok {
		http.Redirect(w, req, r.host.URL+"/"+file+"?sig=fixture", http.StatusFound)
	} else {
		http.NotFound(w, req)
	}
}

func (r *Releases) serve(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	name := strings.TrimPrefix(req.URL.Path, "/")
	r.gets[name]++
	if data, ok := r.files[name]; ok {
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

// Publish stores a signed release and makes it the latest.
func (r *Releases) Publish(version, channel string, bins map[string][]byte) {
	sums := Sums(version, channel, bins)
	r.mu.Lock()
	defer r.mu.Unlock()
	for name, data := range bins {
		r.files[version+"/"+name] = data
	}
	r.files[version+"/SHA256SUMS"] = sums
	r.files[version+"/SHA256SUMS.sig"] = Sign(r.Key, sums)
	r.files[version+"/latest"] = []byte(version + "\n")
	r.latest = version
}

// Put replaces one file of a release (to tamper with it).
func (r *Releases) Put(version, name string, data []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.files[version+"/"+name] = data
}

// Alias publishes the files of an old release as version, the latest.
func (r *Releases) Alias(version, old string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for name, data := range r.files {
		if file, ok := strings.CutPrefix(name, old+"/"); ok {
			r.files[version+"/"+file] = data
		}
	}
	r.files[version+"/latest"] = []byte(version + "\n")
	r.latest = version
}

// SetLatest makes version the latest.
func (r *Releases) SetLatest(version string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.latest = version
}

// Gets counts downloads of "<version>/<name>".
func (r *Releases) Gets(path string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.gets[path]
}
