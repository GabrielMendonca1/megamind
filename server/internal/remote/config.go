// Package remote runs the optional tools of a server that reach other machines
// over SSH: the companies' virtual machines, and one owner's Mac and WhatsApp.
// It decides nothing about people: the caller says who may do what.
package remote

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/mail"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

type sshTarget struct {
	Host            string `json:"host"`
	Port            int    `json:"port"`
	User            string `json:"user"`
	KnownHostsEntry string `json:"known_hosts_entry"`
	KeyFile         string `json:"key_file,omitempty"`
	signer          ssh.Signer
	address         string
	hostKey         ssh.PublicKey
}

// VM is a machine of a company.
type VM struct {
	sshTarget
	ID      string `json:"id"`
	Company string `json:"empresa"`
	Label   string `json:"label,omitempty"`
}

// Ref is the machine's address in the tools: <company>:<id>.
func (v VM) Ref() string { return v.Company + ":" + v.ID }

type macConfig struct {
	sshTarget
	Owners []string `json:"owners"`
}

type whatsappConfig struct {
	sshTarget
	Command string   `json:"command"`
	Owners  []string `json:"owners"`
}

// Targets are the machines of a server. The zero value has none. People are
// named by the e-mail of their account.
type Targets struct {
	VMs       []VM
	mac       *macConfig
	whatsapp  *whatsappConfig
	operators map[string][]string
	// OwnersSync is a program to run after a member leaves a company, by
	// company: it takes the person's own SSH keys off the machines.
	OwnersSync map[string]string

	limit   limiter
	catalog waCatalog
	db      *sql.DB
	key     []byte // signs command digests in the audit
}

// Use gives the targets the database of their audit and the key of its digests.
func (t *Targets) Use(db *sql.DB, key []byte) { t.db, t.key = db, key }

// Operator reports whether email is listed as an operator of company.
func (t *Targets) Operator(company, email string) bool {
	return slices.Contains(t.operators[company], email)
}

// MacOwner reports whether email owns the Mac.
func (t *Targets) MacOwner(email string) bool {
	return t.mac != nil && slices.Contains(t.mac.Owners, email)
}

// WhatsAppOwner reports whether email owns the WhatsApp.
func (t *Targets) WhatsAppOwner(email string) bool {
	return t.whatsapp != nil && slices.Contains(t.whatsapp.Owners, email)
}

// Personal reports whether a Mac or a WhatsApp is configured.
func (t *Targets) Personal() bool { return t.mac != nil || t.whatsapp != nil }

var (
	targetName  = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	sshHostName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9.-]{0,252}$`)
	sshUser     = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_.-]{0,63}$`)
)

func (t *sshTarget) validate() error {
	if t.Port == 0 {
		t.Port = 22
	}
	if (net.ParseIP(t.Host) == nil && !sshHostName.MatchString(t.Host)) || t.Port < 1 || t.Port > 65535 || !sshUser.MatchString(t.User) {
		return errors.New("invalid SSH host, port or user")
	}
	t.address = net.JoinHostPort(t.Host, strconv.Itoa(t.Port))
	marker, hosts, key, _, rest, err := ssh.ParseKnownHosts([]byte(t.KnownHostsEntry))
	if err != nil || marker != "" || len(hosts) != 1 || hosts[0] != knownhosts.Normalize(t.address) || len(bytes.TrimSpace(rest)) != 0 {
		return errors.New("known_hosts_entry must pin one key of this exact host")
	}
	t.hostKey = key
	return nil
}

// setting reads the JSON of name, or of the file in its _FILE form.
func setting(name string, out any) error {
	raw, file := os.Getenv(name), os.Getenv(strings.TrimSuffix(name, "_JSON")+"_FILE")
	if raw != "" && file != "" {
		return fmt.Errorf("use %s or its file, not both", name)
	}
	if file != "" {
		data, err := os.ReadFile(file)
		if err != nil {
			return fmt.Errorf("the file of %s cannot be read", name)
		}
		if raw = string(data); raw == "" {
			return fmt.Errorf("the file of %s is empty", name)
		}
	}
	if raw == "" {
		return nil
	}
	d := json.NewDecoder(strings.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(out) != nil {
		return fmt.Errorf("invalid JSON in %s", name)
	}
	if _, err := d.Token(); err != io.EOF {
		return fmt.Errorf("invalid JSON in %s", name)
	}
	return nil
}

func emails(name string, list []string) error {
	for i, v := range list {
		v = strings.ToLower(strings.TrimSpace(v))
		if a, err := mail.ParseAddress(v); err != nil || a.Address != v {
			return fmt.Errorf("%s lists people by the e-mail of their account", name)
		}
		list[i] = v
	}
	return nil
}

// Load reads the targets from the environment.
func Load() (*Targets, error) {
	t := &Targets{}
	for name, out := range map[string]any{"MEGAMIND_VMS_JSON": &t.VMs, "MEGAMIND_VM_OPERATORS_JSON": &t.operators,
		"MEGAMIND_MAC_JSON": &t.mac, "MEGAMIND_WHATSAPP_JSON": &t.whatsapp, "MEGAMIND_OWNERS_SYNC_HOOKS_JSON": &t.OwnersSync} {
		if err := setting(name, out); err != nil {
			return nil, err
		}
	}
	for company, list := range t.operators {
		if !targetName.MatchString(company) {
			return nil, errors.New("invalid company in MEGAMIND_VM_OPERATORS_JSON")
		}
		if err := emails("MEGAMIND_VM_OPERATORS_JSON", list); err != nil {
			return nil, err
		}
	}
	for company, path := range t.OwnersSync {
		if !targetName.MatchString(company) || !filepath.IsAbs(path) {
			return nil, errors.New("invalid MEGAMIND_OWNERS_SYNC_HOOKS_JSON")
		}
	}
	var targets []*sshTarget
	seen := map[string]bool{}
	for i := range t.VMs {
		v := &t.VMs[i]
		if !targetName.MatchString(v.ID) || !targetName.MatchString(v.Company) || seen[v.Ref()] {
			return nil, errors.New("invalid or repeated id or empresa in MEGAMIND_VMS_JSON")
		}
		if err := v.validate(); err != nil {
			return nil, fmt.Errorf("MEGAMIND_VMS_JSON, %s: %w", v.Ref(), err)
		}
		seen[v.Ref()] = true
		targets = append(targets, &v.sshTarget)
	}
	if t.mac != nil {
		if err := t.mac.validate(); err != nil {
			return nil, fmt.Errorf("MEGAMIND_MAC_JSON: %w", err)
		}
		if err := emails("MEGAMIND_MAC_JSON", t.mac.Owners); err != nil {
			return nil, err
		}
		targets = append(targets, &t.mac.sshTarget)
	}
	if wa := t.whatsapp; wa != nil {
		if err := wa.validate(); err != nil {
			return nil, fmt.Errorf("MEGAMIND_WHATSAPP_JSON: %w", err)
		}
		if strings.TrimSpace(wa.Command) == "" || len(wa.Command) > 4096 || strings.ContainsAny(wa.Command, "\x00\r\n") || len(wa.Owners) == 0 {
			return nil, errors.New("MEGAMIND_WHATSAPP_JSON needs command and owners")
		}
		if err := emails("MEGAMIND_WHATSAPP_JSON", wa.Owners); err != nil {
			return nil, err
		}
		targets = append(targets, &wa.sshTarget)
	}
	keys := map[string]bool{}
	for _, target := range targets {
		if target.KeyFile == "" {
			return nil, errors.New("every SSH target needs its own key_file")
		}
		data, err := os.ReadFile(target.KeyFile)
		if err != nil {
			return nil, errors.New("an SSH key_file cannot be read")
		}
		key, err := ssh.ParsePrivateKey(data)
		clear(data)
		if err != nil {
			return nil, errors.New("an SSH key_file is invalid or has a passphrase")
		}
		fingerprint := ssh.FingerprintSHA256(key.PublicKey())
		if keys[fingerprint] {
			return nil, errors.New("every SSH target needs a different key")
		}
		keys[fingerprint] = true
		target.signer = key
	}
	return t, nil
}
