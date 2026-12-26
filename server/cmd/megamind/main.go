// megamind is a Megamind server.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/henrygd/beszel/internal/account"
	"github.com/henrygd/beszel/internal/megamind"
	"golang.org/x/crypto/acme/autocert"
)

const usage = `megamind: a Megamind server

  megamind serve                          run it
  megamind company add <slug> --name "Acme" --owner ana@acme.com
                                          create a company; prints a sign-in link for its owner
  megamind login-link <email>             print a one-time sign-in link for a person
  megamind admin <slug> [--listen 127.0.0.1:8091]
                                          open the database of a company in the browser: records,
                                          roles, GitHub logins, logs, backups; until Ctrl-C
  megamind backup                         make a backup now; the server makes one a day
  megamind rotate-key                     replace the server's secret; restart it afterwards
  megamind smoke token|room|revoke <slug> [email]
                                          for a check in production: a connector token (15 minutes),
                                          its private room, and the end of those tokens
  megamind health [url]                   exit 0 if the server answers

Settings (environment):
  MEGAMIND_URL       public address, https://megamind.example.com (required)
  MEGAMIND_DATA      data directory (./data)
  MEGAMIND_BACKUPS   folder of the daily backups ($MEGAMIND_DATA/backups), or off
  MEGAMIND_LISTEN    where to listen (127.0.0.1:8090), behind a proxy that does https;
                     "https" listens on ports 443 and 80 and gets its own certificate
  MEGAMIND_TRUSTED_PROXY_CIDRS   addresses of that proxy (this computer)
  SMTP_HOST SMTP_PORT SMTP_FROM SMTP_USER SMTP_PASSWORD[_FILE]
                     sign-in codes and invitations by e-mail; without it, use login-link
  MEGAMIND_MM_RELEASES   folder with the mm releases to install from this server ($MEGAMIND_DATA/mm)

All settings: server/README.md. The commands work while the server runs.`

func main() {
	log.SetFlags(0)
	if err := run(os.Args[1:]); err != nil {
		log.Fatalf("megamind: %v", err)
	}
}

func run(args []string) error {
	command := ""
	if len(args) > 0 {
		command, args = args[0], args[1:]
	}
	switch command {
	case "serve":
		return serve()
	case "company":
		if len(args) < 2 || args[0] != "add" {
			return errors.New(usage)
		}
		return addCompany(args[1], args[2:])
	case "login-link":
		if len(args) != 1 {
			return errors.New(usage)
		}
		return withServer(func(s *account.Server) error { return printLink(s, args[0]) })
	case "admin":
		return admin(args)
	case "smoke":
		if len(args) < 2 || (len(args) == 3) == (args[0] == "revoke") || len(args) > 3 {
			return errors.New(usage)
		}
		return withServer(func(s *account.Server) error {
			token, err := s.Smoke(args[1], args[0], append(args, "")[2])
			if err == nil && token != "" {
				fmt.Println(token)
			}
			return err
		})
	case "backup":
		return withServer(func(s *account.Server) error {
			path, err := s.Backup(context.Background())
			if err == nil {
				fmt.Println(path)
			}
			return err
		})
	case "rotate-key":
		config, err := account.LoadConfig()
		if err == nil {
			err = account.RotateKey(config.Data)
		}
		if err == nil {
			fmt.Println("New key written. Restart the server to use it.\nPeople and computers stay signed in. Invitations still waiting to be sent must be reissued.")
		}
		return err
	case "health":
		target := "http://127.0.0.1:8090"
		if len(args) == 1 {
			target = args[0]
		}
		return health(target)
	case "version":
		commit, built := megamind.Version()
		fmt.Println(commit, built)
		return nil
	case "help", "-h", "--help":
		fmt.Println(usage)
		return nil
	}
	return errors.New(usage)
}

func withServer(fn func(*account.Server) error) error {
	config, err := account.LoadConfig()
	if err != nil {
		return err
	}
	s, err := account.Open(config)
	if err != nil {
		return err
	}
	defer s.Close()
	return fn(s)
}

func addCompany(slug string, args []string) error {
	f := flag.NewFlagSet("company add", flag.ContinueOnError)
	name := f.String("name", slug, "display name")
	owner := f.String("owner", "", "e-mail of the first owner")
	if err := f.Parse(args); err != nil {
		return err
	}
	if *owner == "" || f.NArg() != 0 {
		return errors.New(usage)
	}
	return withServer(func(s *account.Server) error {
		if err := s.AddCompany(slug, *name, *owner); err != nil {
			return err
		}
		fmt.Printf("Company %s created.\n", slug)
		return printLink(s, *owner)
	})
}

func admin(args []string) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	f := flag.NewFlagSet("admin", flag.ContinueOnError)
	listen := f.String("listen", "127.0.0.1:8091", "address of the admin page; keep it on this computer")
	if err := f.Parse(args[1:]); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return withServer(func(s *account.Server) error {
		return s.Admin(ctx, args[0], *listen, func(url, email, password string) {
			fmt.Printf("%s\nE-mail:   %s\nPassword: %s (until this command ends)\n", url, email, password)
		})
	})
}

func printLink(s *account.Server, email string) error {
	link, err := s.LoginLink(email)
	if err == nil {
		fmt.Printf("Sign-in link for %s (15 minutes, one use):\n%s\n", email, link)
	}
	return err
}

func health(target string) error {
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Get(target + "/api/health")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answered %d", target, resp.StatusCode)
	}
	return nil
}

func serve() error {
	config, err := account.LoadConfig()
	if err != nil {
		return err
	}
	listen := os.Getenv("MEGAMIND_LISTEN")
	if listen == "" {
		listen = "127.0.0.1:8090"
	}
	if host, _, err := net.SplitHostPort(listen); err == nil && net.ParseIP(host).IsLoopback() && os.Getenv("MEGAMIND_TRUSTED_PROXY_CIDRS") == "" {
		// Only programs on this computer can connect: the proxy.
		os.Setenv("MEGAMIND_TRUSTED_PROXY_CIDRS", "127.0.0.0/8,::1/128")
	}
	s, err := account.Open(config)
	if err != nil {
		return err
	}
	defer s.Close()
	s.OpenCompanies()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Streams and long polls end with the server.
	requests, endRequests := context.WithCancel(context.Background())
	defer endRequests()
	server := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 5 * time.Minute, WriteTimeout: 5 * time.Minute,
		IdleTimeout: time.Minute, MaxHeaderBytes: 32 << 10, BaseContext: func(net.Listener) context.Context { return requests }}
	failed := make(chan error, 2)
	if listen == "https" {
		address, _ := url.Parse(config.URL)
		certs := &autocert.Manager{Prompt: autocert.AcceptTOS, Cache: autocert.DirCache(filepath.Join(config.Data, "certificates")), HostPolicy: autocert.HostWhitelist(address.Hostname())}
		server.Addr, server.TLSConfig = ":https", certs.TLSConfig()
		server.TLSConfig.MinVersion = tls.VersionTLS12
		go func() { failed <- http.ListenAndServe(":http", certs.HTTPHandler(nil)) }()
		go func() { failed <- server.ListenAndServeTLS("", "") }()
	} else {
		ln, err := net.Listen("tcp", listen)
		if err != nil {
			return err
		}
		go func() { failed <- server.Serve(ln) }()
	}
	worked := make(chan struct{})
	go func() { defer close(worked); s.Work(ctx) }()
	log.Printf("Megamind serves %s (listening on %s)", config.URL, listen)

	select {
	case err = <-failed:
		stop()
	case <-ctx.Done():
	}
	endRequests()
	grace, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if e := server.Shutdown(grace); e != nil && err == nil {
		err = e
	}
	<-worked
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
