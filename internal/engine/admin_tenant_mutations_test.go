package engine

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func seedAdminTenantJSON(s *Store, slug string, now time.Time) {
	s.Accounts["account"] = &Account{ID:"account", Email:"owner@example.test", Restaurant:"Cafe", Slug:slug, CreatedAt:now}
	s.Tenants["tenant"] = &Tenant{ID:"tenant", AccountID:"account", Slug:slug, Status:"provisioned", Branch:"Main"}
	s.Subs["subscription"] = &Subscription{ID:"subscription", AccountID:"account", Status:"expired",
		PlanID:"growth", MonthlyPaisa:1200000, CurrentPeriodEnd:now.Add(-time.Hour), TrialEndsAt:now.Add(-time.Hour)}
}

func TestAdminTenantJSONMutationsRollbackAndValidation(t *testing.T) {
	now:=time.Date(2026,12,15,12,0,0,0,time.UTC)
	s,err:=NewStore(filepath.Join(t.TempDir(),"missing","store.json"))
	if err!=nil {t.Fatal(err)}
	seedAdminTenantJSON(s,"rollback-cafe",now)
	s.Tenants["tenant"].Status="suspended"
	beforeTenant:=*s.Tenants["tenant"]
	beforeSub:=*s.Subs["subscription"]
	if err:=s.SetTenantSuspended("rollback-cafe",false,now);!errors.Is(err,ErrTenantStoreUnavailable) {
		t.Fatalf("activation save failure: %v",err)
	}
	if !reflect.DeepEqual(*s.Tenants["tenant"], beforeTenant) || *s.Subs["subscription"] != beforeSub {
		t.Fatal("failed activation did not roll back tenant and subscription")
	}
	if err:=s.ExtendTrial("rollback-cafe",14,now);!errors.Is(err,ErrTenantStoreUnavailable) {
		t.Fatalf("trial save failure: %v",err)
	}
	if !reflect.DeepEqual(*s.Tenants["tenant"], beforeTenant) || *s.Subs["subscription"] != beforeSub {
		t.Fatal("failed trial extension did not roll back tenant and subscription")
	}
	if err:=s.ExtendTrial("rollback-cafe",0,now);!errors.Is(err,ErrInvalidTrialDays) {
		t.Fatalf("zero days: %v",err)
	}
	if err:=s.ExtendTrial("rollback-cafe",366,now);!errors.Is(err,ErrInvalidTrialDays) {
		t.Fatalf("too many days: %v",err)
	}
	if err:=s.SetTenantSuspended("missing-cafe",true,now);!errors.Is(err,ErrTenantNotFound) {
		t.Fatalf("missing tenant: %v",err)
	}
}

func TestAdminTenantJSONExtendTrialRequiresSubscription(t *testing.T) {
	s,err:=NewStore("")
	if err!=nil {t.Fatal(err)}
	now:=time.Date(2026,12,15,12,0,0,0,time.UTC)
	s.Tenants["tenant"]=&Tenant{ID:"tenant",AccountID:"account",Slug:"no-sub-cafe",Status:"suspended"}
	if err:=s.ExtendTrial("no-sub-cafe",7,now);!errors.Is(err,ErrTenantSubscriptionNotFound) {
		t.Fatalf("missing subscription: %v",err)
	}
	if s.Tenants["tenant"].Status!="suspended" {t.Fatal("tenant changed without a subscription")}
}

func TestAdminTenantMutationRoutesConfirmOnlyCommittedChanges(t *testing.T) {
	s,err:=NewStore("")
	if err!=nil {t.Fatal(err)}
	now:=time.Date(2026,12,15,12,0,0,0,time.UTC)
	seedAdminTenantJSON(s,"route-cafe",now)
	h:=Handler(s)
	path:="/api/v1/admin/tenants/route-cafe"

	for _,tc:=range []struct{suffix,body string;want int}{
		{"/extend-trial","not-json",http.StatusBadRequest},
		{"/extend-trial",`{"days":366}`,http.StatusBadRequest},
		{"/extend-trial",`{"days":7,"unexpected":true}`,http.StatusBadRequest},
		{"/extend-trial",`{"days":7} {}`,http.StatusBadRequest},
	} {
		rec:=adminReq(h,"POST",path+tc.suffix,tc.body,MasterAdminEmail)
		if rec.Code!=tc.want {t.Fatalf("%s %s: got %d body=%s",tc.suffix,tc.body,rec.Code,rec.Body.String())}
	}
	if rec:=adminReq(h,"POST","/api/v1/admin/tenants/missing/suspend","",MasterAdminEmail);rec.Code!=http.StatusNotFound {
		t.Fatalf("missing tenant status %d",rec.Code)
	}
	if rec:=adminReq(h,"GET","/api/v1/admin/tenants/missing","",MasterAdminEmail);rec.Code!=http.StatusNotFound {
		t.Fatalf("missing tenant detail status %d",rec.Code)
	}
	if rec:=adminReq(h,"POST",path+"/extend-trial",`{"days":7}`,"ordinary@example.test");rec.Code!=http.StatusForbidden {
		t.Fatalf("non-admin status %d",rec.Code)
	}
	rec:=adminReq(h,"POST",path+"/suspend","",MasterAdminEmail)
	if rec.Code!=http.StatusOK||rec.Header().Get("Cache-Control")!="no-store"||
		!strings.Contains(rec.Body.String(),`"confirmed":true`)||
		!strings.Contains(rec.Body.String(),`"tenant_status":"suspended"`) {
		t.Fatalf("suspend not explicitly confirmed: %d %s",rec.Code,rec.Body.String())
	}
	rec=adminReq(h,"POST",path+"/activate","",MasterAdminEmail)
	if rec.Code!=http.StatusOK||!strings.Contains(rec.Body.String(),`"confirmed":true`)||
		!strings.Contains(rec.Body.String(),`"tenant_status":"provisioned"`) {
		t.Fatalf("activation not confirmed: %d %s",rec.Code,rec.Body.String())
	}
	rec=adminReq(h,"POST",path+"/extend-trial",`{"days":7}`,MasterAdminEmail)
	if rec.Code!=http.StatusOK||!strings.Contains(rec.Body.String(),`"confirmed":true`)||
		!strings.Contains(rec.Body.String(),`"subscription_status":"trial"`) {
		t.Fatalf("trial extension not confirmed: %d %s",rec.Code,rec.Body.String())
	}
	rec=adminReq(h,"GET",path,"",MasterAdminEmail)
	if rec.Code!=http.StatusOK||strings.Contains(rec.Body.String(),`"confirmed"`) {
		t.Fatalf("read detail incorrectly claims mutation confirmation: %d %s",rec.Code,rec.Body.String())
	}
}

func TestAdminTenantMutationPostgresCommitAndRollback(t *testing.T) {
	s,other:=billingTestStores(t)
	now:=time.Date(2026,12,15,12,0,0,0,time.UTC)
	f:=seedBillingFixture(t,s,"tenant-mutation",now)
	ctx:=context.Background()
	if _,err:=s.pg.Exec(ctx,"UPDATE tenants SET status='suspended' WHERE id=$1",f.tenant);err!=nil {t.Fatal(err)}
	if _,err:=s.pg.Exec(ctx,"UPDATE subscriptions SET status='expired' WHERE id=$1",f.subscription);err!=nil {t.Fatal(err)}
	if err:=other.SetTenantSuspended(f.slug,false,now);err!=nil {t.Fatalf("activate: %v",err)}
	var tenantStatus,subStatus string
	var period time.Time
	if err:=s.pg.QueryRow(ctx,`SELECT t.status,s.status,s.current_period_end FROM tenants t JOIN subscriptions s ON s.account_id=t.account_id WHERE t.id=$1`,f.tenant).Scan(&tenantStatus,&subStatus,&period);err!=nil {t.Fatal(err)}
	if tenantStatus!="provisioned"||subStatus!="active"||!period.Equal(now.AddDate(0,1,0)) {
		t.Fatalf("activation commit mismatch: tenant=%s sub=%s period=%s",tenantStatus,subStatus,period)
	}
	if err:=other.ExtendTrial(f.slug,14,now);err!=nil {t.Fatalf("extend trial: %v",err)}
	if err:=s.pg.QueryRow(ctx,`SELECT t.status,s.status,s.trial_ends_at FROM tenants t JOIN subscriptions s ON s.account_id=t.account_id WHERE t.id=$1`,f.tenant).Scan(&tenantStatus,&subStatus,&period);err!=nil {t.Fatal(err)}
	if tenantStatus!="provisioned"||subStatus!="trial"||!period.Equal(now.AddDate(0,1,14)) {
		t.Fatalf("trial commit mismatch: tenant=%s sub=%s end=%s",tenantStatus,subStatus,period)
	}
	if _,err:=s.pg.Exec(ctx,"DELETE FROM subscriptions WHERE account_id=$1",f.account);err!=nil {t.Fatal(err)}
	if _,err:=s.pg.Exec(ctx,"UPDATE tenants SET status='suspended' WHERE id=$1",f.tenant);err!=nil {t.Fatal(err)}
	if err:=other.ExtendTrial(f.slug,7,now);!errors.Is(err,ErrTenantSubscriptionNotFound) {
		t.Fatalf("missing PG subscription: %v",err)
	}
	if err:=s.pg.QueryRow(ctx,"SELECT status FROM tenants WHERE id=$1",f.tenant).Scan(&tenantStatus);err!=nil {t.Fatal(err)}
	if tenantStatus!="suspended" {t.Fatalf("PG partial tenant mutation was not rolled back: %s",tenantStatus)}
	if err:=other.SetTenantSuspended("missing-tenant",true,now);!errors.Is(err,ErrTenantNotFound) {
		t.Fatalf("missing PG tenant: %v",err)
	}
}

func TestAdminTenantMutationPostgresFailureIsUnavailable(t *testing.T) {
	s,other:=billingTestStores(t)
	f:=seedBillingFixture(t,s,"tenant-store-failure",time.Now().UTC())
	if _,err:=s.pg.Exec(context.Background(),"ALTER TABLE tenants RENAME TO tenants_unavailable");err!=nil {t.Fatal(err)}
	if err:=other.SetTenantSuspended(f.slug,true,time.Now().UTC());!errors.Is(err,ErrTenantStoreUnavailable) {
		t.Fatalf("query failure not typed unavailable: %v",err)
	}
	rec:=adminReq(Handler(other),"POST","/api/v1/admin/tenants/"+f.slug+"/suspend","",MasterAdminEmail)
	if rec.Code!=http.StatusServiceUnavailable||strings.Contains(rec.Body.String(),"tenants_unavailable") {
		t.Fatalf("route leaked DB failure or returned wrong status: %d %s",rec.Code,rec.Body.String())
	}
}
