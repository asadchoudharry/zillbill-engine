package main

import (
	"log"
	"net/http"
	"os"

	"zillbill/engine/internal/engine"
)

func main() {
	addr := os.Getenv("ZILLBILL_ADDR")
	if addr == "" {
		addr = "127.0.0.1:18100"
	}
	store, err := engine.NewStore(os.Getenv("ZILLBILL_STORE"))
	if err != nil {
		log.Fatal(err)
	}
	cfg := engine.OIDCConfigFromEnv()
	if cfg.Issuer != "" {
		log.Printf("zillbill engine OIDC issuer %s audience %s header_admin=%v", cfg.Issuer, cfg.Audience, cfg.AllowHeaderAdmin)
	} else {
		log.Printf("zillbill engine WARNING: no ZILLBILL_OIDC_ISSUER, header admin check only (loopback/dev)")
	}
	log.Printf("zillbill engine listening on %s", addr)
	log.Fatal(http.ListenAndServe(addr, engine.HandlerWithConfig(store, cfg)))
}
