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
	log.Printf("zillbill engine listening on %s", addr)
	log.Fatal(http.ListenAndServe(addr, engine.Handler(store)))
}
