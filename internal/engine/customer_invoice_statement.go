package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
)

var errInvoiceStatementNotFound = errors.New("invoice not found")

// This is a read-only account statement, not a gateway receipt or a tax invoice.
// The account name is its current value, not an invented historical snapshot.
type customerInvoiceStatement struct {
	Invoice    Invoice
	Restaurant string
}

func (s *Store) customerInvoiceStatement(ctx context.Context, email, id string) (customerInvoiceStatement, error) {
	var out customerInvoiceStatement
	if ctx == nil || ctx.Err() != nil {
		return out, errCustomerStoreUnavailable
	}
	email = normalizeEmail(email)
	if id == "" || len(id) > 128 || email == "" {
		return out, errInvoiceStatementNotFound
	}
	if s.pg != nil {
		tx, err := s.pg.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		if err != nil {
			return out, errCustomerStoreUnavailable
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		account, err := customerAccountByEmailQuery(ctx, tx, email)
		if err != nil {
			return out, err
		}
		if account == nil {
			return out, errInvoiceStatementNotFound
		}
		i := &out.Invoice
		err = tx.QueryRow(ctx, `SELECT id,account_id,amount_paisa,status,kind,
			COALESCE(period_start,created_at),COALESCE(period_end,created_at),created_at,paid_at
			FROM invoices WHERE account_id=$1 AND id=$2`, account.ID, id).
			Scan(&i.ID, &i.AccountID, &i.AmountPaisa, &i.Status, &i.Kind,
				&i.PeriodStart, &i.PeriodEnd, &i.CreatedAt, &i.PaidAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return out, errInvoiceStatementNotFound
		}
		if err != nil || i.ID != id || i.AccountID != account.ID || ctx.Err() != nil {
			return out, errCustomerStoreUnavailable
		}
		out.Restaurant = account.Restaurant
		if err := tx.Commit(ctx); err != nil {
			return customerInvoiceStatement{}, errCustomerStoreUnavailable
		}
		return out, nil
	}

	account, err := s.customerAccountByEmail(ctx, email)
	if err != nil {
		return out, err
	}
	if account == nil {
		return out, errInvoiceStatementNotFound
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	inv, exists := s.Invoices[id]
	if !exists {
		return out, errInvoiceStatementNotFound
	}
	if inv == nil || inv.ID != id || inv.AccountID == "" {
		return out, errCustomerStoreUnavailable
	}
	if inv.AccountID != account.ID {
		return out, errInvoiceStatementNotFound
	}
	out.Invoice = *inv
	out.Restaurant = account.Restaurant
	// Match the legacy PostgreSQL COALESCE behavior.
	if out.Invoice.PeriodStart.IsZero() {
		out.Invoice.PeriodStart = out.Invoice.CreatedAt
	}
	if out.Invoice.PeriodEnd.IsZero() {
		out.Invoice.PeriodEnd = out.Invoice.CreatedAt
	}
	return out, nil
}

func statementAmount(paisa int64) string {
	whole, fraction := paisa/100, paisa%100
	sign := ""
	if paisa < 0 {
		sign = "-"
		whole, fraction = -whole, -fraction
	}
	return fmt.Sprintf("PKR %s%d.%02d", sign, whole, fraction)
}

func statementDate(t time.Time) string {
	if t.IsZero() {
		return "Not recorded"
	}
	return t.UTC().Format("02 Jan 2006")
}

type invoiceStatementView struct {
	Reference, Restaurant, Amount, Kind, Status, PeriodStart, PeriodEnd, Issued, PaidDate, StatusNote string
}

func makeInvoiceStatementView(record customerInvoiceStatement) invoiceStatementView {
	inv := record.Invoice
	view := invoiceStatementView{
		Reference: inv.ID, Restaurant: record.Restaurant, Amount: statementAmount(inv.AmountPaisa),
		PeriodStart: statementDate(inv.PeriodStart), PeriodEnd: statementDate(inv.PeriodEnd),
		Issued: statementDate(inv.CreatedAt), PaidDate: "Not applicable",
	}
	switch inv.Kind {
	case "initial":
		view.Kind = "Initial subscription invoice"
	case "renewal":
		view.Kind = "Subscription renewal invoice"
	default:
		view.Kind = "Subscription invoice"
	}
	switch inv.Status {
	case "paid":
		view.Status = "Paid"
		view.StatusNote = "Payment is recorded as confirmed in Zill Bill. This statement is not a bank or payment-gateway receipt."
		view.PaidDate = "Not recorded"
		if inv.PaidAt != nil {
			view.PaidDate = statementDate(*inv.PaidAt)
		}
	case "unpaid":
		view.Status = "Unpaid"
		view.StatusNote = "Payment has not been confirmed in Zill Bill. Refer to your dashboard for current billing instructions."
	case "void":
		view.Status = "Void"
		view.StatusNote = "This invoice has been voided. This statement does not request payment."
	default:
		view.Status = "Status unavailable"
		view.StatusNote = "Contact support to verify the recorded status."
	}
	return view
}

// All interpolated fields are escaped by html/template. No script, remote
// fonts, images, payment URL or unverified statutory details are included.
var invoiceStatementTemplate = template.Must(template.New("invoice-statement").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Zill Bill - invoice {{.Reference}}</title>
<style>
:root{color-scheme:light;font-family:Arial,Helvetica,sans-serif;color:#101820;background:#f7f8f3}
*{box-sizing:border-box}body{margin:0;padding:32px 16px}
main{max-width:780px;margin:auto;background:#fff;border:1px solid #dce0d6;border-radius:16px;overflow:hidden}
header{background:#101820;color:white;padding:28px 32px}header p{margin:0 0 8px;color:#c8f546;font-size:13px;letter-spacing:1px;text-transform:uppercase;font-weight:700}
h1{font-size:26px;margin:0}h2{font-size:16px;margin:0 0 12px}
.content{padding:28px 32px}.summary{display:flex;justify-content:space-between;flex-wrap:wrap;gap:16px;border-bottom:1px solid #dce0d6;padding-bottom:24px;margin-bottom:24px}
.label,dt{font-size:12px;color:#475569}dd{margin:4px 0 0;font-weight:600;overflow-wrap:anywhere}
.amount{font-size:30px;font-weight:700;margin:8px 0 0;overflow-wrap:anywhere}
.status{display:inline-block;border:1px solid #a8b29f;border-radius:6px;padding:7px 12px;font-weight:700;margin-top:8px}
dl{display:grid;grid-template-columns:repeat(2,minmax(0,1fr));gap:20px;margin:0 0 24px}
.note{border-top:1px solid #dce0d6;padding-top:20px;font-size:13px;line-height:1.6;color:#475569}
footer{padding:16px 32px;border-top:1px solid #dce0d6;color:#475569;font-size:12px;line-height:1.5}
@media(max-width:480px){header,.content,footer{padding:20px}dl{grid-template-columns:1fr}.amount{font-size:25px}}
@media print{ @page{margin:14mm} :root,body{background:white}body{padding:0}main{border:0;border-radius:0;max-width:none}header{background:white;color:#101820;border-bottom:2px solid #101820;padding:0 0 20px}header p{color:#101820}.content{padding:20px 0}footer{padding:16px 0}.summary,dl,.note{break-inside:avoid}.screen-only{display:none} }
</style>
</head>
<body>
<main>
<header><p>Zill Bill / Rektrs (Private) Limited</p><h1>Subscription invoice statement</h1></header>
<div class="content">
<div class="summary">
<div><div class="label">Recorded invoice amount</div><div class="amount">{{.Amount}}</div></div>
<div><div class="label">Recorded status</div><div class="status">{{.Status}}</div></div>
</div>
<h2>Invoice details</h2>
<dl>
<div><dt>Invoice reference</dt><dd>{{.Reference}}</dd></div>
<div><dt>Restaurant (current account name)</dt><dd>{{.Restaurant}}</dd></div>
<div><dt>Invoice type</dt><dd>{{.Kind}}</dd></div>
<div><dt>Issued</dt><dd>{{.Issued}}</dd></div>
<div><dt>Billing period start</dt><dd>{{.PeriodStart}}</dd></div>
<div><dt>Billing period end</dt><dd>{{.PeriodEnd}}</dd></div>
<div><dt>Confirmed payment date</dt><dd>{{.PaidDate}}</dd></div>
<div><dt>Currency</dt><dd>PKR</dd></div>
</dl>
<div class="note"><p>{{.StatusNote}}</p><p>Dates are shown in UTC. This is a statement of the existing subscription invoice record, not a statutory tax invoice or proof of a gateway transaction.</p><p class="screen-only">Use your browser's Print command to print or save a PDF copy.</p></div>
</div>
<footer>Every Order. One System. &middot; Zill Bill subscription billing</footer>
</main>
</body>
</html>`))

func renderCustomerInvoiceStatement(record customerInvoiceStatement) ([]byte, error) {
	var buf bytes.Buffer
	if err := invoiceStatementTemplate.Execute(&buf, makeInvoiceStatementView(record)); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (s *Store) handleCustomerInvoiceStatement(w http.ResponseWriter, r *http.Request, sess *session) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
	record, err := s.customerInvoiceStatement(r.Context(), sess.Email, r.PathValue("id"))
	if errors.Is(err, errInvoiceStatementNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "Invoice not found."})
		return
	}
	if err != nil {
		customerError(w, err)
		return
	}
	body, err := renderCustomerInvoiceStatement(record)
	if err != nil {
		customerError(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Disposition", "inline")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}
