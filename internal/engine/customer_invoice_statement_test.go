package engine

import (
	"strings"
	"testing"
	"time"
)

func TestInvoiceStatementRendering(t *testing.T) {
	at := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	record := customerInvoiceStatement{
		Restaurant: "A & B <b>Restaurant</b>",
		Invoice: Invoice{
			ID: "test-invoice", AmountPaisa: 123456, Status: "void",
			Kind: "renewal", CreatedAt: at, PeriodStart: at, PeriodEnd: at.AddDate(0, 1, 0),
		},
	}
	body, err := renderCustomerInvoiceStatement(record)
	if err != nil {
		t.Fatal(err)
	}
	html := string(body)
	for _, want := range []string{"PKR 1234.56", "15 Dec 2026", "15 Jan 2027", ">Void<", "does not request payment", "A &amp; B &lt;b&gt;Restaurant&lt;/b&gt;"} {
		if !strings.Contains(html, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(html, "<b>Restaurant</b>") {
		t.Fatal("restaurant name was interpreted as markup")
	}
	record.Invoice.Status = "unknown"
	if view := makeInvoiceStatementView(record); view.Status != "Status unavailable" {
		t.Fatal("unknown status must not be represented as payment confirmation")
	}
	record.Invoice.Status = "paid"
	if view := makeInvoiceStatementView(record); view.PaidDate != "Not recorded" {
		t.Fatal("missing paid date was invented")
	}
	record.Invoice.PaidAt = &at
	if view := makeInvoiceStatementView(record); view.PaidDate != "15 Dec 2026" {
		t.Fatal("recorded payment date missing")
	}
}

func TestStatementAmount(t *testing.T) {
	for _, tc := range []struct {
		paisa int64
		want  string
	}{
		{0, "PKR 0.00"}, {1, "PKR 0.01"}, {600000, "PKR 6000.00"}, {-1, "PKR -0.01"},
		{9223372036854775807, "PKR 92233720368547758.07"},
		{-9223372036854775808, "PKR -92233720368547758.08"},
	} {
		if got := statementAmount(tc.paisa); got != tc.want {
			t.Errorf("amount(%d)=%q want %q", tc.paisa, got, tc.want)
		}
	}
}
