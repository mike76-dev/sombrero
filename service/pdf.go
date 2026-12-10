package service

import (
	"bytes"
	_ "embed"
	"fmt"
	"strings"

	"codeberg.org/go-pdf/fpdf"
	"github.com/mike76-dev/sombrero/stores"
	"golang.org/x/text/currency"
)

// The typeface of the invoices, embedded so that any script a billing address
// is written in comes out; see fonts/LICENSE.
var (
	//go:embed fonts/DejaVuSans.ttf
	fontRegular []byte
	//go:embed fonts/DejaVuSans-Bold.ttf
	fontBold []byte
)

// invoiceDocument is what an invoice is rendered from, as it stands at issue.
type invoiceDocument struct {
	invoice stores.Invoice
	renter  stores.Renter
	plan    stores.Plan
	cfg     stores.ServiceConfig
}

// renderInvoice lays the invoice out on an A4 page in the order the fields are
// required: issuer, recipient, number and date, service, amounts, due date, footer.
func renderInvoice(d invoiceDocument) ([]byte, error) {
	inv := d.invoice
	pdf := fpdf.New("P", "mm", "A4", "")
	pdf.AddUTF8FontFromBytes("DejaVu", "", fontRegular)
	pdf.AddUTF8FontFromBytes("DejaVu", "B", fontBold)
	pdf.SetMargins(20, 20, 20)
	pdf.SetAutoPageBreak(true, 20)
	pdf.AddPage()
	line := func(h float64, style string, size float64, text string) {
		pdf.SetFont("DejaVu", style, size)
		pdf.MultiCell(0, h, text, "", "L", false)
	}

	line(5, "", 10, strings.TrimSpace(d.cfg.Billing.Issuer))
	pdf.Ln(8)
	recipient := []string{d.renter.BillingName}
	if d.renter.BillingAddress != "" {
		recipient = append(recipient, strings.TrimSpace(d.renter.BillingAddress))
	}
	if d.renter.TaxID != "" {
		recipient = append(recipient, "Tax ID: "+d.renter.TaxID)
	}
	line(5, "", 10, strings.Join(recipient, "\n"))
	pdf.Ln(10)

	line(8, "B", 16, "Invoice "+inv.Number)
	line(5, "", 10, "Issue date: "+day(inv.IssuedAt))
	pdf.Ln(6)

	// The service: one line, with the period beside it and the net amount at the right.
	pdf.SetFont("DejaVu", "B", 10)
	pdf.CellFormat(100, 6, "Service", "B", 0, "L", false, 0, "")
	pdf.CellFormat(40, 6, "Period", "B", 0, "L", false, 0, "")
	pdf.CellFormat(30, 6, "Amount", "B", 1, "R", false, 0, "")
	pdf.SetFont("DejaVu", "", 10)
	y := pdf.GetY()
	pdf.MultiCell(100, 5, fmt.Sprintf("%s: network storage, %s, up to %d members, %d workgroups", inv.PlanName, formatBytes(uint64(d.plan.QuotaBytes)), d.plan.MaxMembers, d.plan.MaxWorkgroups), "", "L", false)
	end := pdf.GetY()
	pdf.SetXY(120, y)
	pdf.MultiCell(40, 5, day(inv.PeriodStart)+" to\n"+day(inv.PeriodEnd), "", "L", false)
	end = max(end, pdf.GetY())
	pdf.SetXY(160, y)
	pdf.CellFormat(30, 5, money(inv.Net, inv.Currency), "", 1, "R", false, 0, "")
	pdf.SetY(end + 4)

	amount := func(label, value string, bold bool) {
		style := ""
		if bold {
			style = "B"
		}
		pdf.SetFont("DejaVu", style, 10)
		pdf.CellFormat(140, 6, label, "", 0, "R", false, 0, "")
		pdf.CellFormat(30, 6, value, "", 1, "R", false, 0, "")
	}
	amount("Net amount", money(inv.Net, inv.Currency), false)
	if inv.TaxRate > 0 {
		amount(fmt.Sprintf("Tax %s %%", percent(inv.TaxRate)), money(inv.Tax, inv.Currency), false)
	}
	if inv.CreditApplied > 0 {
		amount("Credit applied", "-"+money(inv.CreditApplied, inv.Currency), false)
	}
	amount("Total due", money(inv.Total, inv.Currency), true)
	if inv.TaxNote != "" {
		pdf.Ln(2)
		line(5, "", 9, inv.TaxNote)
	}
	pdf.Ln(8)

	switch {
	case inv.Status == stores.InvoicePaid:
		line(5, "", 10, "Settled from the credit on your account. Nothing is due.")
	default:
		line(5, "", 10, "Due on "+day(inv.DueAt)+".")
		if d.cfg.PublicURL != "" {
			pdf.SetFont("DejaVu", "", 10)
			url := strings.TrimRight(d.cfg.PublicURL, "/") + "/renter/invoices/" + inv.Number
			pdf.WriteLinkString(5, "Pay this invoice: "+url, url)
			pdf.Ln(5)
		}
	}

	footer := "Hosted service of the issuer named above."
	if d.cfg.TermsVersion != "" {
		footer += " Terms of service, version " + d.cfg.TermsVersion + "."
	}
	pdf.SetY(-30)
	line(4, "", 8, footer)

	var buf bytes.Buffer
	if err := pdf.Output(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// money formats an amount in the smallest unit of the currency with the
// currency's own number of decimals, the code after it.
func money(amount int64, code string) string {
	return decimal(amount, code) + " " + code
}

// scale is the number of decimals of the currency, two where the code is unknown.
func scale(code string) int {
	if unit, err := currency.ParseISO(code); err == nil {
		scale, _ := currency.Standard.Rounding(unit)
		return scale
	}
	return 2
}

// decimal is money without the code: the plain number, as a ledger holds it.
func decimal(amount int64, code string) string {
	scale := scale(code)
	sign := ""
	if amount < 0 {
		sign, amount = "-", -amount
	}
	if scale == 0 {
		return fmt.Sprintf("%s%d", sign, amount)
	}
	div := int64(1)
	for range scale {
		div *= 10
	}
	return fmt.Sprintf("%s%d.%0*d", sign, amount/div, scale, amount%div)
}

// percent formats a rate in hundredths of a percent, without trailing zeros.
func percent(rate int) string {
	s := fmt.Sprintf("%d.%02d", rate/100, rate%100)
	return strings.TrimRight(strings.TrimRight(s, "0"), ".")
}

// formatBytes prints a size in decimal units, as the web UI does.
func formatBytes(n uint64) string {
	units := []string{"B", "KB", "MB", "GB", "TB", "PB"}
	value, i := float64(n), 0
	for value >= 1000 && i < len(units)-1 {
		value, i = value/1000, i+1
	}
	if i == 0 {
		return fmt.Sprintf("%d B", n)
	}
	return strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%.2f", value), "0"), ".") + " " + units[i]
}
