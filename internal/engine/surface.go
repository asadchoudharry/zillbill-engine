package engine

// Surface workspace: what a role link opens. Before this fix a surface
// page only offered "Open dashboard", so the owner clicked Cashier/Chef/
// Waiter and bounced straight back. Now an authorised session (owner
// cookie scoped to .zillbill.com, or a staff PIN session) opens the
// surface itself: POS order pad, Kitchen tickets, Waiter tables, Pay
// settlement and Owner summary, driven by the tenant's real menu/tables.
// Orders placed here are kept in the browser on the tenant origin and
// shared between surfaces on that origin; live POS sync lands behind
// these same links.

import (
	"encoding/json"
	"fmt"
	"html"
)

func surfaceWorkspaceHTML(restaurant string, ten *Tenant, surface *Surface, who string) string {
	name := html.EscapeString(restaurant)
	branch := html.EscapeString(ten.Branch)
	base := "https://" + ten.Slug + "." + TenantDomain
	menu := ten.MenuItems
	if len(menu) == 0 {
		menu = []MenuItem{{Name: "Demo Chicken Karahi", PricePaisa: 145000}, {Name: "Demo Chicken Biryani", PricePaisa: 45000}, {Name: "Demo Seekh Kebab", PricePaisa: 65000}, {Name: "Demo Mint Margarita", PricePaisa: 25000}}
	}
	menuJSON, _ := json.Marshal(menu)
	tables := ten.TablesCount
	if tables <= 0 {
		tables = 12
	}
	nav := ""
	for _, sf := range Surfaces {
		cls := "btn ghost"
		if sf.ID == surface.ID {
			cls = "btn"
		}
		nav += fmt.Sprintf(`<a class="%s" href="%s%s">%s</a> `, cls, base, sf.Path, html.EscapeString(sf.Role))
	}
	return `
<h1>` + html.EscapeString(surface.Product) + `</h1>
<p class="lede"><strong>` + name + `</strong> · ` + branch + ` — ` + html.EscapeString(surface.Role) + ` workspace. Signed in as ` + html.EscapeString(who) + `.</p>
<p style="margin:22px 0 6px">` + nav + `<a class="btn ghost" href="https://app.` + TenantDomain + `/dashboard">Dashboard</a></p>
<div id="surfaceApp" class="grid"></div>
<p class="note" id="surfaceNote"></p>
<p class="foot">Every Order. One System. · <a href="` + base + `/">All surfaces</a></p>
</div>
<style>
.menu-grid{display:grid;grid-template-columns:repeat(auto-fill,minmax(170px,1fr));gap:12px}
.menu-item{text-align:left;background:#fff;border:1px solid #E3E7DC;border-radius:18px;padding:16px;cursor:pointer;font:inherit}
.menu-item b{display:block;font-size:16px}.menu-item span{color:#64748B}
.table-grid{display:grid;grid-template-columns:repeat(auto-fill,minmax(96px,1fr));gap:12px}
.table-cell{background:#fff;border:1px solid #E3E7DC;border-radius:16px;padding:18px 10px;text-align:center;font-weight:700}
.ticket{background:#101820;color:#F7F8F3;border-radius:20px;padding:20px}
.ticket .role{color:#C8F546}.ticket li{margin:4px 0 4px 18px}
.wide{grid-column:1/-1}input,select{font:inherit}
</style>
<script>
var MENU=` + string(menuJSON) + `, TABLES=` + fmt.Sprint(tables) + `, SURFACE="` + surface.ID + `", KEY="zb-orders-` + ten.Slug + `";
function orders(){try{return JSON.parse(localStorage.getItem(KEY)||"[]")}catch(e){return[]}}
function save(o){try{localStorage.setItem(KEY,JSON.stringify(o))}catch(e){}}
function rs(p){return "Rs "+Math.round(p/100).toLocaleString("en-PK")}
function esc(s){return String(s).replace(/[&<>"]/g,function(c){return{"&":"&amp;","<":"&lt;",">":"&gt;",'"':"&quot;"}[c]})}
var app=document.getElementById("surfaceApp"), note=document.getElementById("surfaceNote");
function orderPad(title){
  var cart={};
  app.innerHTML='<article class="card wide"><p class="role">'+title+'</p><h2>Menu</h2><div class="menu-grid" id="menuGrid"></div></article>'+
  '<article class="card wide"><h2>Current order</h2><div id="cartLines"><p>No items yet — tap a menu item.</p></div>'+
  '<p style="margin:14px 0"><label>Table / counter <input id="ordTable" value="Counter" style="min-height:44px;padding:8px 12px;border:1px solid #CBD5C0;border-radius:12px"></label></p>'+
  '<button class="btn" id="placeOrder" type="button">Place order</button> <span id="ordMsg" role="status"></span></article>';
  var grid=document.getElementById("menuGrid");
  MENU.forEach(function(m,i){
    var b=document.createElement("button");b.type="button";b.className="menu-item";
    b.innerHTML="<b>"+esc(m.name)+"</b><span>"+(m.price_paisa?rs(m.price_paisa):"Price at counter")+"</span>";
    b.onclick=function(){cart[i]=(cart[i]||0)+1;render()};
    grid.appendChild(b);
  });
  function total(){var t=0;Object.keys(cart).forEach(function(i){t+=(MENU[i].price_paisa||0)*cart[i]});return t}
  function render(){
    var keys=Object.keys(cart);
    document.getElementById("cartLines").innerHTML=keys.length?keys.map(function(i){
      return "<p>"+cart[i]+" × "+esc(MENU[i].name)+" — "+rs((MENU[i].price_paisa||0)*cart[i])+"</p>"}).join("")+"<p style='margin-top:10px'><strong>Total "+rs(total())+"</strong></p>"
      :"<p>No items yet — tap a menu item.</p>";
  }
  document.getElementById("placeOrder").onclick=function(){
    var keys=Object.keys(cart); if(!keys.length)return;
    var o=orders();
    o.push({id:"ZB-"+Date.now().toString(36).toUpperCase(),table:document.getElementById("ordTable").value||"Counter",
      items:keys.map(function(i){return{name:MENU[i].name,qty:cart[i],price_paisa:MENU[i].price_paisa||0}}),
      total_paisa:total(),status:"kitchen",at:new Date().toISOString()});
    save(o); cart={}; render();
    document.getElementById("ordMsg").textContent="Order sent to kitchen ✓";
  };
  note.textContent="Orders placed here appear on the Kitchen, Pay and Owner surfaces on this restaurant address.";
}
if(SURFACE==="pos"){orderPad("Cashier — counter till")}
else if(SURFACE==="waiter"){
  var cells="";for(var i=1;i<=TABLES;i++)cells+='<div class="table-cell">Table '+i+'</div>';
  app.innerHTML='<article class="card wide"><p class="role">Waiter / Service</p><h2>'+TABLES+' tables — '+esc("` + branch + `")+'</h2><div class="table-grid">'+cells+'</div></article>';
  var pad=document.createElement("div");pad.className="wide";app.appendChild(pad);
  orderPad("Waiter — table order");
  note.textContent="Set the table name on the order before placing it; the kitchen sees it on the ticket.";
}
else if(SURFACE==="kitchen"){
  var o=orders().filter(function(x){return x.status==="kitchen"});
  app.innerHTML=o.length?o.map(function(x){
    return '<article class="ticket"><p class="role">'+esc(x.table)+' · '+esc(x.id)+'</p><ul>'+
      x.items.map(function(it){return "<li>"+it.qty+" × "+esc(it.name)+"</li>"}).join("")+
      '</ul><button class="btn" type="button" data-done="'+esc(x.id)+'">Mark ready</button></article>'}).join("")
    :'<article class="card wide"><h2>No tickets waiting</h2><p>Orders from POS and Waiter appear here, oldest first.</p></article>';
  app.querySelectorAll("[data-done]").forEach(function(b){b.onclick=function(){
    var all=orders();all.forEach(function(x){if(x.id===b.dataset.done)x.status="ready"});save(all);location.reload();}});
}
else if(SURFACE==="pay"){
  var open=orders().filter(function(x){return x.status!=="paid"});
  app.innerHTML=open.length?open.map(function(x){
    return '<article class="card"><p class="role">'+esc(x.table)+' · '+esc(x.status)+'</p><h2>'+rs(x.total_paisa)+'</h2><p>'+
      x.items.map(function(it){return it.qty+" × "+esc(it.name)}).join("<br>")+
      '</p><button class="btn" type="button" data-pay="'+esc(x.id)+'">Settle bill</button></article>'}).join("")
    :'<article class="card wide"><h2>Nothing to settle</h2><p>Open bills from POS and Waiter appear here for checkout and split billing.</p></article>';
  app.querySelectorAll("[data-pay]").forEach(function(b){b.onclick=function(){
    var all=orders();all.forEach(function(x){if(x.id===b.dataset.pay)x.status="paid"});save(all);location.reload();}});
}
else if(SURFACE==="owner"){
  var all=orders(), paid=all.filter(function(x){return x.status==="paid"});
  var sales=paid.reduce(function(t,x){return t+x.total_paisa},0);
  app.innerHTML=
   '<article class="card"><p class="role">Sales settled</p><h2>'+rs(sales)+'</h2><p>'+paid.length+' paid orders on this address.</p></article>'+
   '<article class="card"><p class="role">Live orders</p><h2>'+all.filter(function(x){return x.status!=="paid"}).length+'</h2><p>In kitchen / ready / awaiting payment.</p></article>'+
   '<article class="card"><p class="role">Menu</p><h2>'+MENU.length+' items</h2><p>'+MENU.map(function(m){return esc(m.name)}).join("<br>")+'</p></article>'+
   '<article class="card"><p class="role">Tables</p><h2>'+TABLES+'</h2><p>'+esc("` + branch + `")+'</p></article>';
  note.textContent="Plan, trial and invoice are managed from the dashboard; this surface is the live floor view.";
}
</script></body></html>`
}
