package main

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"regexp"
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
type vmConfig struct {
	sshTarget
	ID      string `json:"id"`
	Company string `json:"empresa"`
	Label   string `json:"label,omitempty"`
}

func (v vmConfig) ref() string { return v.Company + ":" + v.ID }

type macConfig struct {
	sshTarget
	Owners       []string `json:"owner_ids"`
	LegacyOwners []string `json:"owner_emails,omitempty"`
}

type whatsappConfig struct {
	sshTarget
	Command string   `json:"command"`
	Owners  []string `json:"owner_ids"`
}

type remoteConfig struct {
	whatsapp  *whatsappConfig
	vms       []vmConfig
	mac       *macConfig
	operators map[string][]string
}

var sshHostName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9.-]{0,252}$`)
var sshUser = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_.-]{0,63}$`)
var hubUserID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

func (t *sshTarget) validate() error {
	if t.Port == 0 {
		t.Port = 22
	}
	if (net.ParseIP(t.Host) == nil && !sshHostName.MatchString(t.Host)) || t.Port < 1 || t.Port > 65535 || !sshUser.MatchString(t.User) {
		return errors.New("host, port ou user SSH inválido")
	}
	t.address = net.JoinHostPort(t.Host, strconv.Itoa(t.Port))
	marker, hosts, key, _, rest, err := ssh.ParseKnownHosts([]byte(t.KnownHostsEntry))
	if err != nil || marker != "" || len(hosts) != 1 || hosts[0] != knownhosts.Normalize(t.address) || len(bytes.TrimSpace(rest)) != 0 {
		return errors.New("known_hosts_entry deve fixar uma chave para o destino exato")
	}
	t.hostKey = key
	return nil
}

func remoteJSON(name string, out any) error {
	raw, file := os.Getenv(name), os.Getenv(strings.TrimSuffix(name, "_JSON")+"_FILE")
	if raw != "" && file != "" {
		return fmt.Errorf("use %s ou o arquivo correspondente, não ambos", name)
	}
	if file != "" {
		data, err := os.ReadFile(file)
		if err != nil {
			return fmt.Errorf("não foi possível ler o arquivo de %s", name)
		}
		raw = string(data)
		if raw == "" {
			return fmt.Errorf("arquivo de %s vazio", name)
		}
	}
	if raw != "" && decodeJSONFromString(raw, out) != nil {
		return fmt.Errorf("JSON inválido em %s", name)
	}
	return nil
}

func loadRemote(companies map[string]bool) (remoteConfig, error) {
	var cfg remoteConfig
	if _, set := os.LookupEnv("BROKER_SSH_KEY_FILE"); set {
		return cfg, errors.New("BROKER_SSH_KEY_FILE foi removido; use key_file em cada alvo")
	}
	if err := remoteJSON("BROKER_VMS_JSON", &cfg.vms); err != nil {
		return cfg, err
	}
	if err := remoteJSON("BROKER_WHATSAPP_JSON", &cfg.whatsapp); err != nil {
		return cfg, err
	}
	if err := remoteJSON("BROKER_MAC_JSON", &cfg.mac); err != nil {
		return cfg, err
	}
	if err := remoteJSON("BROKER_VM_OPERATORS_JSON", &cfg.operators); err != nil {
		return cfg, err
	}
	for company, ids := range cfg.operators {
		if !companies[company] {
			return cfg, errors.New("empresa desconhecida em BROKER_VM_OPERATORS_JSON")
		}
		for _, id := range ids {
			if !hubUserID.MatchString(id) {
				return cfg, errors.New("BROKER_VM_OPERATORS_JSON espera IDs de conta do hub, não e-mails")
			}
		}
	}
	seen := map[string]bool{}
	for i := range cfg.vms {
		v := &cfg.vms[i]
		if !companyID.MatchString(v.ID) || !companies[v.Company] || seen[v.ref()] {
			return cfg, errors.New("ID ou empresa inválida/duplicada em BROKER_VMS_JSON")
		}
		if err := v.validate(); err != nil {
			return cfg, fmt.Errorf("VM %s: %w", v.ref(), err)
		}
		seen[v.ref()] = true
	}
	if cfg.mac != nil {
		if cfg.mac.Owners != nil && cfg.mac.LegacyOwners != nil {
			return cfg, errors.New("use apenas owner_ids no Mac")
		}
		if cfg.mac.Owners == nil {
			cfg.mac.Owners = cfg.mac.LegacyOwners
		}
		if err := cfg.mac.validate(); err != nil {
			return cfg, fmt.Errorf("Mac: %w", err)
		}
		for _, owner := range cfg.mac.Owners {
			c, id, ok := strings.Cut(owner, ":")
			if !ok || !companies[c] || !hubUserID.MatchString(id) {
				return cfg, errors.New("owner_ids espera IDs no formato empresa:id_do_hub, não e-mails")
			}
		}
	}
	if wa := cfg.whatsapp; wa != nil {
		if err := wa.validate(); err != nil {
			return cfg, fmt.Errorf("WhatsApp: %w", err)
		}
		if strings.TrimSpace(wa.Command) == "" || len(wa.Command) > 4096 || strings.ContainsAny(wa.Command, "\x00\r\n") || len(wa.Owners) == 0 {
			return cfg, errors.New("BROKER_WHATSAPP_JSON exige command e owner_ids")
		}
		for _, owner := range wa.Owners {
			c, id, ok := strings.Cut(owner, ":")
			if !ok || !companies[c] || !hubUserID.MatchString(id) {
				return cfg, errors.New("owner_ids espera IDs no formato empresa:id_do_hub")
			}
		}
	}
	var targets []*sshTarget
	for i := range cfg.vms {
		targets = append(targets, &cfg.vms[i].sshTarget)
	}
	if cfg.mac != nil {
		targets = append(targets, &cfg.mac.sshTarget)
	}
	if cfg.whatsapp != nil {
		targets = append(targets, &cfg.whatsapp.sshTarget)
	}
	seenKeys := map[string]bool{}
	for _, target := range targets {
		if target.KeyFile == "" {
			return cfg, errors.New("key_file é obrigatório para todos os alvos SSH")
		}
		data, err := os.ReadFile(target.KeyFile)
		if err != nil {
			return cfg, errors.New("não foi possível ler a chave SSH")
		}
		key, err := ssh.ParsePrivateKey(data)
		clear(data)
		if err != nil {
			return cfg, errors.New("chave SSH inválida ou protegida por senha")
		}
		fingerprint := ssh.FingerprintSHA256(key.PublicKey())
		if seenKeys[fingerprint] {
			return cfg, errors.New("cada alvo deve usar uma chave SSH distinta")
		}
		seenKeys[fingerprint] = true
		target.signer = key
	}
	return cfg, nil
}
