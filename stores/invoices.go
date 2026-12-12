package stores

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"go.sia.tech/core/types"
)

// ErrInvoiceState is returned when an invoice is not in a state the action applies to.
var ErrInvoiceState = errors.New("the invoice is not in a state that allows this")

// InvoiceStatus is where an invoice stands.
type InvoiceStatus string

const (
	InvoiceDraft    InvoiceStatus = "draft"
	InvoiceOpen     InvoiceStatus = "open"
	InvoicePaid     InvoiceStatus = "paid"
	InvoiceOverdue  InvoiceStatus = "overdue"
	InvoiceVoid     InvoiceStatus = "void"
	InvoiceRefunded InvoiceStatus = "refunded"
)

// PaymentMethod is how an invoice was settled.
type PaymentMethod string

const (
	PaidStripe  PaymentMethod = "stripe"
	PaidSiacoin PaymentMethod = "siacoin"
	PaidCredit  PaymentMethod = "credit"
	PaidManual  PaymentMethod = "manual"
)

// Invoice is an amount for a period in the smallest unit of Currency (ISO 4217).
// TaxRate is in hundredths of a percent; Number is empty until the invoice is issued.
type Invoice struct {
	ID            int           `json:"id"`
	Number        string        `json:"number,omitempty"`
	Renter        int           `json:"renter"`
	PeriodStart   time.Time     `json:"periodStart"`
	PeriodEnd     time.Time     `json:"periodEnd"`
	Plan          string        `json:"plan"`
	PlanName      string        `json:"planName"`
	Currency      string        `json:"currency"`
	Net           int64         `json:"net"`
	TaxRate       int           `json:"taxRate"`
	Tax           int64         `json:"tax"`
	CreditApplied int64         `json:"creditApplied"`
	Total         int64         `json:"total"`
	TaxNote       string        `json:"taxNote,omitempty"`
	Status        InvoiceStatus `json:"status"`
	IssuedAt      time.Time     `json:"issuedAt,omitzero"`
	DueAt         time.Time     `json:"dueAt,omitzero"`
	PaidAt        time.Time     `json:"paidAt,omitzero"`
	PaidVia       PaymentMethod `json:"paidVia,omitempty"`
	PaidReference string        `json:"paidReference,omitempty"`
	ChargeTriedAt time.Time     `json:"chargeTriedAt,omitzero"`     // the last charge of the stored method
	Pending       string        `json:"pendingReference,omitempty"` // the payment under way, such as a direct debit not yet confirmed
	CreatedAt     time.Time     `json:"createdAt"`
}

// Quote is a Siacoin amount for an invoice at a rate in the invoice's currency per siacoin.
type Quote struct {
	ID         int            `json:"id"`
	Invoice    int            `json:"invoice"`
	Hastings   types.Currency `json:"hastings"`
	Rate       float64        `json:"rate"`
	QuotedAt   time.Time      `json:"quotedAt"`
	ValidUntil time.Time      `json:"validUntil"`
}

// LedgerState is how far an output has come.
type LedgerState string

const (
	LedgerPending LedgerState = "pending"
	LedgerSeen    LedgerState = "seen"
	LedgerFinal   LedgerState = "final"
)

// LedgerEntry is one output the receiving wallet saw on a renter's deposit address, valued in
// Currency when first seen. A zero BlockID means not in a block; Invoice and Quote zero, unmatched.
type LedgerEntry struct {
	OutputID  types.Hash256  `json:"outputID"`
	TxnID     types.Hash256  `json:"txnID"`
	Renter    int            `json:"renter"`
	Value     types.Currency `json:"value"`
	Currency  string         `json:"currency"`
	Rate      float64        `json:"rate"`
	FiatValue int64          `json:"fiatValue"`
	Height    uint64         `json:"height,omitempty"`
	BlockID   types.BlockID  `json:"blockID,omitzero"`
	State     LedgerState    `json:"state"`
	SeenAt    time.Time      `json:"seenAt"`
	FinalAt   time.Time      `json:"finalAt,omitzero"`
	Invoice   int            `json:"invoice,omitempty"`
	Quote     int            `json:"quote,omitempty"`
	Credit    int64          `json:"credit"`
}

// InvoiceNumber formats the n-th invoice number of the year.
func InvoiceNumber(year, n int) string {
	return fmt.Sprintf("%d-%05d", year, n)
}

// numeric and parseNumeric carry NUMERIC values through the driver as text.
func numeric(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

func parseNumeric(s string) (float64, error) { return strconv.ParseFloat(s, 64) }

// CreateInvoice stores the invoice as a draft, taking the credit it applies from
// the renter, and returns it as stored; the total is computed here.
func (db *Database) CreateInvoice(inv Invoice) (Invoice, error) {
	inv.Total = inv.Net + inv.Tax - inv.CreditApplied
	if inv.Total < 0 {
		return Invoice{}, errors.New("the credit applied exceeds the invoice amount")
	}
	inv.Currency = strings.ToUpper(inv.Currency)
	err := db.txn(func(ctx context.Context, tx pgx.Tx) error {
		if inv.CreditApplied != 0 {
			if err := addCredit(ctx, tx, inv.Renter, -inv.CreditApplied); err != nil {
				return err
			}
		}
		const query = `
			INSERT INTO invoices (renter, period_start, period_end, plan, plan_name, currency, net, tax_rate, tax, credit_applied, total, tax_note)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
			RETURNING id
		`
		var id int
		err := tx.QueryRow(ctx, query, inv.Renter, inv.PeriodStart, inv.PeriodEnd, inv.Plan, inv.PlanName, inv.Currency, inv.Net, inv.TaxRate, inv.Tax, inv.CreditApplied, inv.Total, inv.TaxNote).Scan(&id)
		if err != nil {
			return fmt.Errorf("failed to create the invoice: %w", err)
		}
		inv, err = loadInvoice(ctx, tx, "id = $1", id)
		return err
	})
	return inv, err
}

const invoiceColumns = `
	id, COALESCE(number, ''), renter, period_start, period_end, plan, plan_name, currency, net, tax_rate, tax,
	credit_applied, total, tax_note, status, issued_at, due_at, paid_at, paid_via, paid_reference, charge_attempted_at, pending_reference, created_at
	FROM invoices
`

// scanInvoice reads an invoice from a row of invoiceColumns.
func scanInvoice(row pgx.Row) (inv Invoice, err error) {
	var issued, due, paid, tried *time.Time
	err = row.Scan(&inv.ID, &inv.Number, &inv.Renter, &inv.PeriodStart, &inv.PeriodEnd, &inv.Plan, &inv.PlanName, &inv.Currency, &inv.Net, &inv.TaxRate, &inv.Tax,
		&inv.CreditApplied, &inv.Total, &inv.TaxNote, &inv.Status, &issued, &due, &paid, &inv.PaidVia, &inv.PaidReference, &tried, &inv.Pending, &inv.CreatedAt)
	if issued != nil {
		inv.IssuedAt = *issued
	}
	if due != nil {
		inv.DueAt = *due
	}
	if paid != nil {
		inv.PaidAt = *paid
	}
	if tried != nil {
		inv.ChargeTriedAt = *tried
	}
	return
}

// loadInvoice reads the one invoice the WHERE clause selects, or ErrNotFound.
func loadInvoice(ctx context.Context, tx pgx.Tx, where string, args ...any) (Invoice, error) {
	inv, err := scanInvoice(tx.QueryRow(ctx, "SELECT "+invoiceColumns+" WHERE "+where, args...))
	if errors.Is(err, pgx.ErrNoRows) {
		return Invoice{}, ErrNotFound
	} else if err != nil {
		return Invoice{}, fmt.Errorf("failed to find the invoice: %w", err)
	}
	return inv, nil
}

// listInvoices reads the invoices the WHERE clause selects, newest first.
func listInvoices(ctx context.Context, tx pgx.Tx, where string, args ...any) (invoices []Invoice, err error) {
	rows, err := tx.Query(ctx, "SELECT "+invoiceColumns+" WHERE "+where+" ORDER BY id DESC", args...)
	if err != nil {
		return nil, fmt.Errorf("failed to list the invoices: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		inv, err := scanInvoice(rows)
		if err != nil {
			return nil, fmt.Errorf("failed to scan the invoice: %w", err)
		}
		invoices = append(invoices, inv)
	}
	return invoices, rows.Err()
}

// IssueInvoice gives the draft the next number of the year of now, makes it due at the time
// and stores the document render produces for it; one the credit covered is paid at once.
func (db *Database) IssueInvoice(id int, now, due time.Time, render func(Invoice) ([]byte, error)) (inv Invoice, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		inv, err = loadInvoice(ctx, tx, "id = $1 FOR UPDATE", id)
		if err != nil {
			return err
		}
		if inv.Status != InvoiceDraft {
			return ErrInvoiceState
		}
		const next = `
			INSERT INTO invoice_sequences (year, last) VALUES ($1, 1)
			ON CONFLICT (year) DO UPDATE SET last = invoice_sequences.last + 1
			RETURNING last
		`
		var n int
		if err := tx.QueryRow(ctx, next, now.UTC().Year()).Scan(&n); err != nil {
			return fmt.Errorf("failed to number the invoice: %w", err)
		}
		inv.Number = InvoiceNumber(now.UTC().Year(), n)
		inv.IssuedAt, inv.DueAt, inv.Status = now, due, InvoiceOpen
		if inv.Total == 0 {
			inv.Status, inv.PaidVia, inv.PaidAt = InvoicePaid, PaidCredit, now
		}
		pdf, err := render(inv)
		if err != nil {
			return fmt.Errorf("failed to render the invoice: %w", err)
		}
		const query = `
			UPDATE invoices SET number = $2, issued_at = $3, due_at = $4, status = $5, paid_via = $6, paid_at = $7, pdf = $8
			WHERE id = $1
		`
		if _, err := tx.Exec(ctx, query, id, inv.Number, inv.IssuedAt, inv.DueAt, inv.Status, inv.PaidVia, nullTime(inv.PaidAt), pdf); err != nil {
			return fmt.Errorf("failed to issue the invoice: %w", err)
		}
		inv, err = loadInvoice(ctx, tx, "id = $1", id)
		return err
	})
	return
}

// Invoice is the invoice with the ID, or ErrNotFound.
func (db *Database) Invoice(id int) (inv Invoice, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		inv, err = loadInvoice(ctx, tx, "id = $1", id)
		return err
	})
	return
}

// InvoiceByNumber is the issued invoice with the number, or ErrNotFound.
func (db *Database) InvoiceByNumber(number string) (inv Invoice, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		inv, err = loadInvoice(ctx, tx, "number = $1", number)
		return err
	})
	return
}

// InvoicePDF is the document stored when the invoice was issued; a draft has none.
func (db *Database) InvoicePDF(id int) (pdf []byte, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		err := tx.QueryRow(ctx, "SELECT pdf FROM invoices WHERE id = $1 AND pdf IS NOT NULL", id).Scan(&pdf)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return fmt.Errorf("failed to read the invoice document: %w", err)
		}
		return nil
	})
	return
}

// Invoices lists the renter's invoices, newest first.
func (db *Database) Invoices(renter int) (invoices []Invoice, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		invoices, err = listInvoices(ctx, tx, "renter = $1", renter)
		return err
	})
	return
}

// OpenInvoices lists the invoices awaiting payment, open and overdue, of every renter.
func (db *Database) OpenInvoices() (invoices []Invoice, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		invoices, err = listInvoices(ctx, tx, "status IN ('open', 'overdue')")
		return err
	})
	return
}

// InvoicesBetween lists the invoices issued from one time up to another, oldest first.
func (db *Database) InvoicesBetween(from, to time.Time) (invoices []Invoice, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, "SELECT "+invoiceColumns+" WHERE issued_at >= $1 AND issued_at < $2 ORDER BY issued_at, id", from, to)
		if err != nil {
			return fmt.Errorf("failed to list the invoices: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			inv, err := scanInvoice(rows)
			if err != nil {
				return fmt.Errorf("failed to scan the invoice: %w", err)
			}
			invoices = append(invoices, inv)
		}
		return rows.Err()
	})
	return
}

// MarkInvoicePaid settles an open or overdue invoice by the method, with the
// payment's reference, at the time.
func (db *Database) MarkInvoicePaid(id int, via PaymentMethod, reference string, at time.Time) error {
	return db.txn(func(ctx context.Context, tx pgx.Tx) error {
		return setInvoiceStatus(ctx, tx, id, []InvoiceStatus{InvoiceOpen, InvoiceOverdue}, InvoicePaid,
			"paid_via = $3, paid_reference = $4, paid_at = $5, pending_reference = ''", via, reference, at)
	})
}

// MarkInvoicePending notes the payment under way for the invoice, or takes it
// off again when cleared with its reference.
func (db *Database) MarkInvoicePending(id int, reference string) error {
	return db.txn(func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, "UPDATE invoices SET pending_reference = $2 WHERE id = $1", id, reference)
		if err != nil {
			return fmt.Errorf("failed to note the payment: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// MarkChargeTried notes that the stored card was charged for the invoice at the time, however it went.
func (db *Database) MarkChargeTried(id int, at time.Time) error {
	return db.txn(func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, "UPDATE invoices SET charge_attempted_at = $2 WHERE id = $1", id, at)
		if err != nil {
			return fmt.Errorf("failed to note the charge: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// InvoiceByReference is the invoice paid with the reference, such as a payment intent, or ErrNotFound.
func (db *Database) InvoiceByReference(reference string) (inv Invoice, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		inv, err = loadInvoice(ctx, tx, "paid_reference = $1 AND paid_reference <> ''", reference)
		return err
	})
	return
}

// ReopenInvoice takes the payment off a paid invoice, which a reorganised
// chain can call for, and makes it open again; the next run finds it overdue if it is.
func (db *Database) ReopenInvoice(id int) error {
	return db.txn(func(ctx context.Context, tx pgx.Tx) error {
		return setInvoiceStatus(ctx, tx, id, []InvoiceStatus{InvoicePaid}, InvoiceOpen,
			"paid_via = '', paid_reference = '', paid_at = NULL")
	})
}

// MarkInvoicesOverdue moves the open invoices due before now to overdue, and
// returns them.
func (db *Database) MarkInvoicesOverdue(now time.Time) (invoices []Invoice, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		const query = `UPDATE invoices SET status = 'overdue' WHERE status = 'open' AND due_at < $1 RETURNING id`
		rows, err := tx.Query(ctx, query, now)
		if err != nil {
			return fmt.Errorf("failed to mark the invoices overdue: %w", err)
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[int])
		if err != nil {
			return fmt.Errorf("failed to mark the invoices overdue: %w", err)
		}
		if len(ids) == 0 {
			return nil
		}
		invoices, err = listInvoices(ctx, tx, "id = ANY($1)", ids)
		return err
	})
	return
}

// VoidInvoice cancels a draft, open or overdue invoice and gives the renter
// back the credit it applied.
func (db *Database) VoidInvoice(id int) error {
	return db.txn(func(ctx context.Context, tx pgx.Tx) error {
		inv, err := loadInvoice(ctx, tx, "id = $1 FOR UPDATE", id)
		if err != nil {
			return err
		}
		if err := setInvoiceStatus(ctx, tx, id, []InvoiceStatus{InvoiceDraft, InvoiceOpen, InvoiceOverdue}, InvoiceVoid, ""); err != nil {
			return err
		}
		if inv.CreditApplied != 0 {
			return addCredit(ctx, tx, inv.Renter, inv.CreditApplied)
		}
		return nil
	})
}

// RefundInvoice records that a paid invoice was refunded.
func (db *Database) RefundInvoice(id int) error {
	return db.txn(func(ctx context.Context, tx pgx.Tx) error {
		return setInvoiceStatus(ctx, tx, id, []InvoiceStatus{InvoicePaid}, InvoiceRefunded, "")
	})
}

// setInvoiceStatus moves the invoice from one of the states to the status, setting the
// extra columns, whose parameters are numbered from $3, with it; ErrInvoiceState otherwise.
func setInvoiceStatus(ctx context.Context, tx pgx.Tx, id int, from []InvoiceStatus, to InvoiceStatus, set string, args ...any) error {
	query := "UPDATE invoices SET status = $2"
	if set != "" {
		query += ", " + set
	}
	query += " WHERE id = $1 AND status = ANY($" + strconv.Itoa(3+len(args)) + ")"
	states := make([]string, len(from))
	for i, s := range from {
		states[i] = string(s)
	}
	tag, err := tx.Exec(ctx, query, append(append([]any{id, to}, args...), states)...)
	if err != nil {
		return fmt.Errorf("failed to update the invoice: %w", err)
	}
	if tag.RowsAffected() == 0 {
		if _, err := loadInvoice(ctx, tx, "id = $1", id); err != nil {
			return err
		}
		return ErrInvoiceState
	}
	return nil
}

// AddQuote records a Siacoin amount for the invoice at the rate, good until the time.
func (db *Database) AddQuote(invoice int, hastings types.Currency, rate float64, validUntil time.Time) (q Quote, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		const query = `
			INSERT INTO quotes (invoice, hastings, rate, valid_until)
			VALUES ($1, $2::numeric, $3::numeric, $4)
			RETURNING id
		`
		var id int
		if err := tx.QueryRow(ctx, query, invoice, hastings.ExactString(), numeric(rate), validUntil).Scan(&id); err != nil {
			return fmt.Errorf("failed to add the quote: %w", err)
		}
		q, err = loadQuote(ctx, tx, "id = $1", id)
		return err
	})
	return
}

const quoteColumns = `id, invoice, hastings::text, rate::text, quoted_at, valid_until FROM quotes`

// loadQuote reads the newest quote the WHERE clause selects, or ErrNotFound.
func loadQuote(ctx context.Context, tx pgx.Tx, where string, args ...any) (Quote, error) {
	var q Quote
	var hastings, rate string
	err := tx.QueryRow(ctx, "SELECT "+quoteColumns+" WHERE "+where+" ORDER BY id DESC LIMIT 1", args...).Scan(&q.ID, &q.Invoice, &hastings, &rate, &q.QuotedAt, &q.ValidUntil)
	if errors.Is(err, pgx.ErrNoRows) {
		return Quote{}, ErrNotFound
	} else if err != nil {
		return Quote{}, fmt.Errorf("failed to find the quote: %w", err)
	}
	if q.Hastings, err = types.ParseCurrency(hastings); err != nil {
		return Quote{}, fmt.Errorf("failed to read the quote: %w", err)
	}
	if q.Rate, err = parseNumeric(rate); err != nil {
		return Quote{}, fmt.Errorf("failed to read the quote: %w", err)
	}
	return q, nil
}

// Quote is the quote with the ID, or ErrNotFound.
func (db *Database) Quote(id int) (q Quote, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		q, err = loadQuote(ctx, tx, "id = $1", id)
		return err
	})
	return
}

// LiveQuote is the invoice's newest quote still valid at the time, or ErrNotFound.
func (db *Database) LiveQuote(invoice int, now time.Time) (q Quote, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		q, err = loadQuote(ctx, tx, "invoice = $1 AND valid_until > $2", invoice, now)
		return err
	})
	return
}

// SaveOutput records the output or updates its progress. The currency, rate,
// value and time of first sight are kept from the first record.
func (db *Database) SaveOutput(e LedgerEntry) error {
	if e.State == "" {
		e.State = LedgerPending
	}
	e.Currency = strings.ToUpper(e.Currency)
	if e.SeenAt.IsZero() {
		e.SeenAt = time.Now()
	}
	var height *int64
	var block []byte
	if e.BlockID != (types.BlockID{}) {
		h := int64(e.Height)
		height, block = &h, e.BlockID[:]
	}
	var invoice, quote *int
	if e.Invoice != 0 {
		invoice = &e.Invoice
	}
	if e.Quote != 0 {
		quote = &e.Quote
	}
	return db.txn(func(ctx context.Context, tx pgx.Tx) error {
		const query = `
			INSERT INTO ledger (output_id, txn_id, renter, value_hastings, currency, rate, fiat_value, height, block_id, state, seen_at, final_at, invoice, quote, credit)
			VALUES ($1, $2, $3, $4::numeric, $5, $6::numeric, $7, $8, $9, $10, $11, $12, $13, $14, $15)
			ON CONFLICT (output_id) DO UPDATE SET
				height = EXCLUDED.height, block_id = EXCLUDED.block_id, state = EXCLUDED.state, final_at = EXCLUDED.final_at,
				invoice = EXCLUDED.invoice, quote = EXCLUDED.quote, credit = EXCLUDED.credit
		`
		_, err := tx.Exec(ctx, query, e.OutputID[:], e.TxnID[:], e.Renter, e.Value.ExactString(), e.Currency, numeric(e.Rate), e.FiatValue,
			height, block, e.State, e.SeenAt, nullTime(e.FinalAt), invoice, quote, e.Credit)
		if err != nil {
			return fmt.Errorf("failed to save the output: %w", err)
		}
		return nil
	})
}

const ledgerColumns = `
	output_id, txn_id, renter, value_hastings::text, currency, rate::text, fiat_value, COALESCE(height, 0), block_id, state, seen_at, final_at,
	COALESCE(invoice, 0), COALESCE(quote, 0), credit
	FROM ledger
`

// scanLedgerEntry reads an entry from a row of ledgerColumns.
func scanLedgerEntry(row pgx.Row) (e LedgerEntry, err error) {
	var output, txn, block []byte
	var value, rate string
	var height int64
	var final *time.Time
	err = row.Scan(&output, &txn, &e.Renter, &value, &e.Currency, &rate, &e.FiatValue, &height, &block, &e.State, &e.SeenAt, &final, &e.Invoice, &e.Quote, &e.Credit)
	if err != nil {
		return
	}
	copy(e.OutputID[:], output)
	copy(e.TxnID[:], txn)
	copy(e.BlockID[:], block)
	e.Height = uint64(height)
	if final != nil {
		e.FinalAt = *final
	}
	if e.Value, err = types.ParseCurrency(value); err != nil {
		return
	}
	e.Rate, err = parseNumeric(rate)
	return
}

// Output is the ledger entry for the output, or ErrNotFound.
func (db *Database) Output(id types.Hash256) (e LedgerEntry, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		e, err = scanLedgerEntry(tx.QueryRow(ctx, "SELECT "+ledgerColumns+" WHERE output_id = $1", id[:]))
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return fmt.Errorf("failed to find the output: %w", err)
		}
		return nil
	})
	return
}

// Ledger lists the outputs seen for the renter, oldest first.
func (db *Database) Ledger(renter int) (entries []LedgerEntry, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, "SELECT "+ledgerColumns+" WHERE renter = $1 ORDER BY seen_at, output_id", renter)
		if err != nil {
			return fmt.Errorf("failed to list the ledger: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			e, err := scanLedgerEntry(rows)
			if err != nil {
				return fmt.Errorf("failed to scan the ledger: %w", err)
			}
			entries = append(entries, e)
		}
		return rows.Err()
	})
	return
}

// InvoiceOutputs lists the outputs matched to the invoice, oldest first.
func (db *Database) InvoiceOutputs(invoice int) ([]LedgerEntry, error) {
	return db.listOutputs("invoice = $1", invoice)
}

// PendingOutputs lists the outputs not confirmed yet, of every renter.
func (db *Database) PendingOutputs() ([]LedgerEntry, error) {
	return db.listOutputs("state = $1", LedgerPending)
}

// listOutputs reads the ledger entries the WHERE clause selects, oldest first.
func (db *Database) listOutputs(where string, args ...any) (entries []LedgerEntry, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, "SELECT "+ledgerColumns+" WHERE "+where+" ORDER BY seen_at, output_id", args...)
		if err != nil {
			return fmt.Errorf("failed to list the ledger: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			e, err := scanLedgerEntry(rows)
			if err != nil {
				return fmt.Errorf("failed to scan the ledger: %w", err)
			}
			entries = append(entries, e)
		}
		return rows.Err()
	})
	return
}

// LedgerBetween lists the outputs first seen from one time up to another, oldest first.
func (db *Database) LedgerBetween(from, to time.Time) (entries []LedgerEntry, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, "SELECT "+ledgerColumns+" WHERE seen_at >= $1 AND seen_at < $2 ORDER BY seen_at, output_id", from, to)
		if err != nil {
			return fmt.Errorf("failed to list the ledger: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			e, err := scanLedgerEntry(rows)
			if err != nil {
				return fmt.Errorf("failed to scan the ledger: %w", err)
			}
			entries = append(entries, e)
		}
		return rows.Err()
	})
	return
}

// DeleteOutput forgets an output, as when a pending transaction is dropped.
func (db *Database) DeleteOutput(id types.Hash256) error {
	return db.txn(func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, "DELETE FROM ledger WHERE output_id = $1", id[:])
		if err != nil {
			return fmt.Errorf("failed to delete the output: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}
