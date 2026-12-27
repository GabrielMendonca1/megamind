package account

import (
	"bufio"
	"net"
	"strings"
	"testing"
)

// A relay that offers no TLS, or fails it, gets nothing: no password, no
// address, no text.
func TestMailNeedsTLS(t *testing.T) {
	for name, starttls := range map[string]string{"no TLS offered": "", "TLS refused": "250-STARTTLS\r\n"} {
		for _, user := range []string{"", "relay-user"} {
			t.Run(name+" "+user, func(t *testing.T) {
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				defer ln.Close()
				said := make(chan []string, 1)
				go func() {
					var lines []string
					defer func() { said <- lines }()
					conn, err := ln.Accept()
					if err != nil {
						return
					}
					defer conn.Close()
					answer := func(text string) { _, _ = conn.Write([]byte(text)) }
					answer("220 relay\r\n")
					in := bufio.NewScanner(conn)
					for in.Scan() {
						lines = append(lines, in.Text())
						switch word, _, _ := strings.Cut(in.Text(), " "); word {
						case "EHLO":
							answer("250-relay\r\n" + starttls + "250 AUTH PLAIN\r\n")
						case "STARTTLS":
							answer("454 not now\r\n")
						case "DATA":
							answer("354 go on\r\n")
						default:
							answer("250 ok\r\n")
						}
					}
				}()
				_, port, _ := net.SplitHostPort(ln.Addr().String())
				m := smtpMailer{host: "127.0.0.1", port: port, from: "mm@example.com", user: user, password: "made-up"}
				if err := m.Send("ana@example.com", "Code", "123456"); err == nil {
					t.Error("sent without TLS")
				}
				for _, line := range <-said {
					if word, _, _ := strings.Cut(line, " "); word != "EHLO" && word != "HELO" && word != "STARTTLS" && word != "QUIT" {
						t.Errorf("said %q without TLS", line)
					}
				}
			})
		}
	}
}
