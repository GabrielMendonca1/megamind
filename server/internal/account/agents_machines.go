package account

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"net/http"
	osexec "os/exec"
	"slices"
	"strings"
	"time"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/henrygd/beszel/internal/remote"
)

// The optional tools of an agent: commands on the companies' machines, and the
// owner's Mac and WhatsApp on a connector of their own. They exist only when
// the operator set them up, for the people the operator listed.

func isPersonalTool(name string) bool { return remote.PersonalTool(name) }
func isMachineTool(name string) bool  { return isPersonalTool(name) || remote.VMTool(name) }

func (s *Server) companyMachines(slug string) (out []megamind.Machine) {
	for _, v := range s.Machines.VMs {
		if v.Company == slug {
			out = append(out, megamind.Machine{ID: v.Ref(), Label: cmp.Or(v.Label, v.ID)})
		}
	}
	return
}

// machineUser is the user in a company of an account that may operate its
// machines now.
func (s *Server) machineUser(slug string, a account) (user string, err error) {
	err = s.inCompany(slug, func(c *megamind.Company) (err error) {
		user, err = c.MachineUser(a.ID, s.Machines.Operator(slug, a.Email))
		return
	})
	return
}

// operates is the machines of the companies of a that a may operate.
func (s *Server) operates(a account) []remote.VM {
	if len(s.Machines.VMs) == 0 {
		return nil
	}
	allowed := map[string]bool{}
	for _, c := range s.companies(a.ID) {
		if slices.ContainsFunc(s.Machines.VMs, func(v remote.VM) bool { return v.Company == c.Slug }) {
			_, err := s.machineUser(c.Slug, a)
			allowed[c.Slug] = err == nil
		}
	}
	return slices.DeleteFunc(slices.Clone(s.Machines.VMs), func(v remote.VM) bool { return !allowed[v.Company] })
}

// agentVMs is the machines g may use: its owner said yes, may operate them, and
// g reaches the company and was not ended there.
func (s *Server) agentVMs(g agent) []remote.VM {
	if !g.machines {
		return nil
	}
	reach := s.reach(g)
	return slices.DeleteFunc(s.operates(g.account), func(v remote.VM) bool {
		return findCompany(reach, v.Company) == nil || s.inCompany(v.Company, func(c *megamind.Company) error { _, err := c.Profile(context.Background(), g.in()); return err }) != nil
	})
}

func (s *Server) personalMachineTools(ctx context.Context, g agent) []map[string]any {
	tools := []map[string]any{}
	if s.Machines.MacOwner(g.Email) {
		tools = append(tools, remote.MacTools()...)
	}
	if s.Machines.WhatsAppOwner(g.Email) {
		tools = append(tools, s.Machines.WhatsAppTools(ctx, g.account.ID)...)
	}
	return tools
}

func (s *Server) machineTool(ctx context.Context, w http.ResponseWriter, g agent, name string, args map[string]any) (any, any) {
	// These outlive the short budget of the other calls.
	hold(w, remote.MaxRun+5*time.Second)
	ctx, cancel := context.WithTimeout(ctx, remote.MaxRun)
	defer cancel()
	result := s.runMachineTool(ctx, g, name, args)
	switch {
	case result.RawError != nil:
		return nil, result.RawError
	case result.Raw != nil:
		return result.Raw, nil
	}
	return textResult(result.Text, result.Failed), nil
}

var errNoMachine = errors.New("VM não autorizada para este agente. Consulte 'vms'.")

func (s *Server) runMachineTool(ctx context.Context, g agent, name string, args map[string]any) remote.Result {
	refuse := func(text string) remote.Result { return remote.Result{Text: text, Failed: true} }
	actor := remote.Actor{Account: g.account.ID, Connection: g.ID}
	still := func(allowed func(string) bool, text string) func(context.Context) (context.Context, func(), error) {
		return func(ctx context.Context) (context.Context, func(), error) {
			if now, ok := s.liveAgent(g.ID); !ok || !allowed(now.Email) {
				return nil, nil, errors.New(text)
			}
			return ctx, func() {}, nil // agentTools ends ctx with the connection
		}
	}
	switch {
	case strings.HasPrefix(name, "mac_"):
		const no = "Mac não autorizado para este agente."
		if !s.Machines.MacOwner(g.Email) {
			return refuse(no)
		}
		actor.Admit = still(s.Machines.MacOwner, no)
		return s.Machines.RunMac(ctx, actor, name, args)
	case strings.HasPrefix(name, "whatsapp_"):
		const no = "WhatsApp não autorizado para este agente."
		if !s.Machines.WhatsAppOwner(g.Email) {
			return refuse(no)
		}
		actor.Admit = still(s.Machines.WhatsAppOwner, no)
		return s.Machines.RunWhatsApp(ctx, actor, name, args)
	}
	vms := s.agentVMs(g)
	if len(vms) == 0 {
		return refuse("Nenhuma VM autorizada para este agente.")
	}
	if name == "vms" {
		if len(args) != 0 {
			return refuse("A ferramenta 'vms' não recebe argumentos.")
		}
		return remote.List(vms)
	}
	ref, _ := args["vm"].(string)
	i := slices.IndexFunc(vms, func(v remote.VM) bool { return v.Ref() == ref })
	if i < 0 {
		return refuse(errNoMachine.Error())
	}
	vm := vms[i]
	actor.Company = vm.Company
	var user string
	// Registered first, checked after: a removal at any moment is seen.
	actor.Admit = func(ctx context.Context) (context.Context, func(), error) {
		ctx, done := s.running.start(ctx, memberKey(vm.Company, g.account.ID), companyKey(vm.Company))
		now, ok := s.liveAgent(g.ID)
		ok = ok && slices.ContainsFunc(s.agentVMs(now), func(v remote.VM) bool { return v.Ref() == ref })
		var err error
		if ok {
			user, err = s.machineUser(vm.Company, g.account)
		}
		if !ok || err != nil {
			done()
			return nil, nil, errNoMachine
		}
		return ctx, done, nil
	}
	actor.Record = func(c remote.Command) error {
		c.User = user
		return s.inCompany(vm.Company, func(in *megamind.Company) error { return in.RecordCommand(c) })
	}
	return s.Machines.RunVM(ctx, actor, vm, name, args)
}

// memberLeft ends what somebody who left a company was running there, and has
// the machines forget their SSH keys.
func (s *Server) memberLeft(slug, account string) {
	if role(s.readDB, slug, account) == "" {
		s.running.end(memberKey(slug, account))
		s.kick()
	}
}

// dueOwnersSync runs the operator's program after somebody left, until it
// succeeds.
func (s *Server) dueOwnersSync(ctx context.Context) (out []work) {
	if len(s.Machines.OwnersSync) == 0 {
		return nil
	}
	rows(s.readDB, func(r *sql.Rows) {
		var slug string
		var rev int64
		scan(r, &slug, &rev)
		program := s.Machines.OwnersSync[slug]
		if program == "" {
			return
		}
		out = append(out, work{"owners:" + slug, func() {
			ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			defer cancel()
			if osexec.CommandContext(ctx, program).Run() == nil {
				s.write(func(tx *sql.Tx) { exec(tx, `DELETE FROM owners_sync WHERE company=? AND rev=?`, slug, rev) })
			}
		}})
	}, `SELECT company,rev FROM owners_sync`)
	return out
}
