package engine

import (
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestDemoStatusJSONConfirmationAndErrors(t *testing.T) {
	s, err := NewStore("")
	if err != nil { t.Fatal(err) }
	now := time.Now().UTC()
	s.DemoRequests["lead"] = &DemoRequest{ID:"lead",FullName:"Owner",BusinessEmail:"owner@example.test",
		RestaurantName:"Cafe",Status:"new",CreatedAt:now}
	if _,err:=s.SetDemoRequestStatus("lead","CONTACTED");err!=nil {t.Fatal(err)}
	if got:=s.DemoRequests["lead"].Status;got!="contacted" {t.Fatalf("status %s",got)}
	if _,err:=s.SetDemoRequestStatus("missing","closed");!errors.Is(err,ErrDemoRequestNotFound) {t.Fatalf("missing: %v",err)}
	if _,err:=s.SetDemoRequestStatus("lead","bogus");!errors.Is(err,ErrInvalidDemoRequestStatus) {t.Fatalf("invalid: %v",err)}
	if _,err:=s.SetDemoRequestStatus("lead","closed");err!=nil {t.Fatal(err)}
	if got:=s.DemoRequests["lead"].Status;got!="closed" {t.Fatalf("status %s",got)}
}

func TestDemoStatusJSONConcurrentConfirmation(t *testing.T) {
	s,err:=NewStore("")
	if err!=nil {t.Fatal(err)}
	s.DemoRequests["lead"]=&DemoRequest{ID:"lead",Status:"new"}
	statuses:=[]string{"new","contacted","closed"}
	type result struct{want string; got *DemoRequest; err error}
	results:=make(chan result,len(statuses)*12)
	var wg sync.WaitGroup
	for i:=0;i<12;i++ {for _,status:=range statuses {
		wg.Add(1)
		go func(status string){defer wg.Done();d,err:=s.SetDemoRequestStatus("lead",status);results<-result{status,d,err}}(status)
	}}
	wg.Wait();close(results)
	for r:=range results {
		if r.err!=nil||r.got==nil||r.got.Status!=r.want {t.Fatalf("unconfirmed mutation: want %s got %+v err %v",r.want,r.got,r.err)}
	}
	if got:=s.DemoRequests["lead"].Status;got!="new"&&got!="contacted"&&got!="closed" {t.Fatalf("invalid final status %q",got)}
}

func TestDemoStatusJSONSaveFailureRollsBackAndReturns503(t *testing.T) {
	dir:=t.TempDir()
	s,err:=NewStore(filepath.Join(dir,"missing","store.json"))
	if err!=nil {t.Fatal(err)}
	s.DemoRequests["lead"]=&DemoRequest{ID:"lead",Status:"new"}
	if _,err:=s.SetDemoRequestStatus("lead","contacted");!errors.Is(err,ErrDemoRequestStoreUnavailable) {t.Fatalf("save failure: %v",err)}
	if got:=s.DemoRequests["lead"].Status;got!="new" {t.Fatalf("in-memory mutation not rolled back: %s",got)}
	rec:=adminReq(Handler(s),"POST","/api/v1/admin/demo-requests/lead/status",`{"status":"contacted"}`,MasterAdminEmail)
	if rec.Code!=http.StatusServiceUnavailable||strings.Contains(rec.Body.String(),"missing") {
		t.Fatalf("storage error response: %d %s",rec.Code,rec.Body.String())
	}
	if s.DemoRequests["lead"].Status!="new" {t.Fatal("HTTP failure left an unpersisted mutation")}
}

func TestDemoStatusRouteErrorCategoriesAndConfirmation(t *testing.T) {
	s,err:=NewStore("")
	if err!=nil {t.Fatal(err)}
	s.DemoRequests["lead"]=&DemoRequest{ID:"lead",Status:"new"}
	h:=Handler(s)
	path:="/api/v1/admin/demo-requests/lead/status"
	for _,tc:=range []struct{body string; status int}{
		{`{"status":"bogus"}`,http.StatusBadRequest},
		{`not-json`,http.StatusBadRequest},
	} {
		if rec:=adminReq(h,"POST",path,tc.body,MasterAdminEmail);rec.Code!=tc.status {t.Fatalf("invalid response %d %s",rec.Code,rec.Body.String())}
	}
	if rec:=adminReq(h,"POST","/api/v1/admin/demo-requests/missing/status",`{"status":"closed"}`,MasterAdminEmail);rec.Code!=http.StatusNotFound {t.Fatalf("missing response %d %s",rec.Code,rec.Body.String())}
	rec:=adminReq(h,"POST",path,`{"status":"contacted"}`,MasterAdminEmail)
	if rec.Code!=http.StatusOK||rec.Header().Get("Cache-Control")!="no-store"||
		!strings.Contains(rec.Body.String(),`"confirmed":true`)||
		!strings.Contains(rec.Body.String(),`"status":"contacted"`) {
		t.Fatalf("confirmation response: %d %s",rec.Code,rec.Body.String())
	}
	if rec:=adminReq(h,"POST",path,`{"status":"closed"}`,"ordinary@example.test");rec.Code!=http.StatusForbidden {t.Fatalf("auth response %d",rec.Code)}
}

func TestDemoStatusPostgresConfirmationAndErrors(t *testing.T) {
	s,other:=billingTestStores(t)
	ctx:=context.Background()
	now:=time.Now().UTC()
	id:=newID()
	_,err:=s.pg.Exec(ctx,§INSERT INTO demo_requests(id,full_name,business_email,phone,restaurant_name,locations,status,created_at)
		VALUES($1,'Owner','owner@example.test','test','Cafe',1,'new',$2)§,id,now)
	if err!=nil {t.Fatal(err)}
	d,err:=other.SetDemoRequestStatus(id,"contacted")
	if err!=nil||d.ID!=id||d.Status!="contacted" {t.Fatalf("PG confirmed update: %+v %v",d,err)}
	if _,err:=other.SetDemoRequestStatus(newID(),"closed");!errors.Is(err,ErrDemoRequestNotFound) {t.Fatalf("PG missing: %v",err)}
	if _,err:=other.SetDemoRequestStatus(id,"bogus");!errors.Is(err,ErrInvalidDemoRequestStatus) {t.Fatalf("PG invalid: %v",err)}
	// A failed statement is unavailable storage, never a false 404.
	if _,err:=s.pg.Exec(ctx,"ALTER TABLE demo_requests RENAME TO demo_requests_unavailable");err!=nil {t.Fatal(err)}
	if _,err:=other.SetDemoRequestStatus(id,"closed");!errors.Is(err,ErrDemoRequestStoreUnavailable) {t.Fatalf("PG failure: %v",err)}
	rec:=adminReq(Handler(other),"POST","/api/v1/admin/demo-requests/"+id+"/status",`{"status":"closed"}`,MasterAdminEmail)
	if rec.Code!=http.StatusServiceUnavailable||strings.Contains(rec.Body.String(),"demo_requests_unavailable") {t.Fatalf("PG HTTP error: %d %s",rec.Code,rec.Body.String())}
}

func TestDemoStatusPostgresConcurrentConfirmation(t *testing.T) {
	s,other:=billingTestStores(t)
	ctx:=context.Background()
	id:=newID()
	_,err:=s.pg.Exec(ctx,`INSERT INTO demo_requests(id,full_name,business_email,phone,restaurant_name,locations,status,created_at)
		VALUES($1,'Owner','owner@example.test','test','Cafe',1,'new',now())`,id)
	if err!=nil {t.Fatal(err)}
	statuses:=[]string{"new","contacted","closed"}
	type result struct{want string;got *DemoRequest;err error}
	results:=make(chan result,30)
	var wg sync.WaitGroup
	for i:=0;i<10;i++ {for _,status:=range statuses {
		wg.Add(1)
		go func(status string){defer wg.Done();d,err:=other.SetDemoRequestStatus(id,status);results<-result{status,d,err}}(status)
	}}
	wg.Wait();close(results)
	for r:=range results {if r.err!=nil||r.got==nil||r.got.ID!=id||r.got.Status!=r.want {t.Fatalf("PG response not confirmed: want %s got %+v err %v",r.want,r.got,r.err)}}
	var final string
	if err:=s.pg.QueryRow(ctx,"SELECT status FROM demo_requests WHERE id=$1",id).Scan(&final);err!=nil {t.Fatal(err)}
	if final!="new"&&final!="contacted"&&final!="closed" {t.Fatalf("invalid final status %s",final)}
	_ = fmt.Sprint(final)
}
