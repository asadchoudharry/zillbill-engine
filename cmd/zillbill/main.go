package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"time"

	"zillbill/engine/internal/engine"
)

func main() {
	addr := os.Getenv("ZILLBILL_ADDR")
	if addr == "" {
		addr = "127.0.0.1:18100"
	}
	var store *engine.Store
	var err error
	if dsn := os.Getenv("ZILLBILL_DATABASE_URL"); dsn != "" {
		// Production: Postgres. Fail fast if unreachable — never fall back
		// to the JSON store and split the data.
		store, err = engine.NewPostgresStore(context.Background(), dsn)
		if err != nil {
			log.Fatalf("zillbill engine postgres store: %v", err)
		}
		log.Printf("zillbill engine store: postgres")
	} else {
		store, err = engine.NewStore(os.Getenv("ZILLBILL_STORE"))
		if err != nil {
			log.Fatal(err)
		}
		log.Printf("zillbill engine WARNING: no ZILLBILL_DATABASE_URL, JSON/dev store only")
	}
	defer store.Close()
	cfg := engine.OIDCConfigFromEnv()
	if cfg.Issuer != "" {
		log.Printf("zillbill engine OIDC issuer %s audience %s header_admin=%v", cfg.Issuer, cfg.Audience, cfg.AllowHeaderAdmin)
	} else {
		log.Printf("zillbill engine WARNING: no ZILLBILL_OIDC_ISSUER, header admin check only (loopback/dev)")
	}
	// Billing cycle: expire trials/periods, suspend tenants, generate
	// renewal invoices and queue reminders. Idempotent, hourly is plenty.
	// Reminders dispatch through Rektrs' own SMTP relay when configured;
	// failures stay queued and retry next tick.
	smtpCfg := engine.SMTPConfigFromEnv()
	var mailer engine.Mailer
	if smtpCfg.Host != "" {
		mailer = engine.SMTPMailer{Cfg: smtpCfg}
		log.Printf("zillbill reminder mailer: %s:%s from %s", smtpCfg.Host, smtpCfg.Port, smtpCfg.From)
	} else {
		log.Printf("zillbill reminder mailer: not configured, reminders stay queued")
	}
	cfg.AuthMailer = mailer
	go func() {
		for {
			res := store.RunBilling(time.Now().UTC())
			if res != (engine.BillingResult{}) {
				log.Printf("zillbill billing run: %+v", res)
			}
			if res.Failed > 0 {
				log.Printf("zillbill billing run incomplete: %d unconfirmed work unit(s); next tick will retry eligible records", res.Failed)
			}
			if mailer != nil {
				if sent, failed := store.DispatchReminders(mailer); sent+failed > 0 {
					log.Printf("zillbill reminder dispatch: sent=%d failed=%d", sent, failed)
				}
			}
			time.Sleep(time.Hour)
		}
	}()
	log.Printf("zillbill engine listening on %s", addr)
	log.Fatal(http.ListenAndServe(addr, engine.HandlerWithConfig(store, cfg)))
}
