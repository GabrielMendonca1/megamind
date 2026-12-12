// Local TLS ingress. ReverseProxy flushes SSE as it arrives.
package main

import (
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"time"
)

func main() {
	upstream, err := url.Parse("http://" + os.Args[3])
	if err != nil {
		log.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	p := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
		r.SetURL(upstream)
		r.Out.Host = r.In.Host
		r.SetXForwarded()
	}}
	fmt.Println("https://" + ln.Addr().String())
	s := &http.Server{Handler: p, ReadHeaderTimeout: 5 * time.Second}
	log.Fatal(s.ServeTLS(ln, os.Args[1], os.Args[2]))
}
