// Terminate TLS here so the Codex fixture handles HTTP/2 without Python dependencies.
package main

import (
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
)

func main() {
	if os.Getenv("PLUGIN_ISOLATED_TEST") != "1" || len(os.Args) != 5 {
		log.Fatal("expected isolated fixture address, port, certificate and key")
	}
	target := &url.URL{Scheme: "http", Host: "127.0.0.1:" + os.Args[2]}
	server := http.Server{Addr: os.Args[1], Handler: httputil.NewSingleHostReverseProxy(target)}
	log.Fatal(server.ListenAndServeTLS(os.Args[3], os.Args[4]))
}
