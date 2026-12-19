// Command dev-idp is a login provider for local development. It accepts every
// username without a password and only listens on localhost.
//
//	go run ./cmd/dev-idp -addr localhost:9000
//
// Every service uses its name as client id and "dev" as secret.
package main

import (
	"flag"
	"log"
	"net/http"
	"time"

	"github.com/SoWieMarkus/gokit/oidc/oidctest"
)

func main() {
	addr := flag.String("addr", "localhost:9000", "address to listen on")
	flag.Parse()

	p, err := oidctest.New("http://"+*addr, map[string]string{"bookmarks": "dev", "homebase": "dev", "schmubble": "dev"})
	if err != nil {
		log.Fatal(err)
	}
	p.Interactive = true
	log.Printf("dev login provider on %s", p.Issuer)
	srv := &http.Server{Addr: *addr, Handler: p, ReadHeaderTimeout: 5 * time.Second}
	log.Fatal(srv.ListenAndServe())
}
