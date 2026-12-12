package stores

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/crypto/bcrypt"
)

var (
	// ErrRenterExists is returned when a renter's e-mail or handle is taken.
	ErrRenterExists = errors.New("a renter with this e-mail address or handle already exists")
	// ErrInvalidHandle is returned for a handle outside 3 to 20 characters of a-z0-9.
	ErrInvalidHandle = errors.New("a handle is 3 to 20 lower-case letters and digits")
	// ErrRenterLogin is returned when an e-mail and password do not match a renter.
	ErrRenterLogin = errors.New("unknown e-mail address or wrong password")
	// ErrDepositAssigned is returned when a renter already has a deposit address.
	ErrDepositAssigned = errors.New("the renter already has a deposit address")
	// ErrInsufficientCredit is returned when more credit is applied than a renter holds.
	ErrInsufficientCredit = errors.New("the renter does not hold that much credit")
)

// handlePattern is what a handle, and so a workgroup name a renter gets, may be.
var handlePattern = regexp.MustCompile(`^[a-z0-9]{3,20}$`)

// Plan is a named quota with a net price per month in the smallest unit of the
// service's currency. The key names the indexd quota, MaxWorkgroups its use count.
type Plan struct {
	Key           string `json:"key"`
	Name          string `json:"name"`
	QuotaBytes    int64  `json:"quotaBytes"`
	Price         int64  `json:"price"`
	MaxMembers    int    `json:"maxMembers"`
	MaxWorkgroups int    `json:"maxWorkgroups"`
	Active        bool   `json:"active"`
}

// RenterStatus is where a renter stands, from signup to closure.
type RenterStatus string

const (
	RenterPending         RenterStatus = "pending"
	RenterAwaitingPayment RenterStatus = "awaiting_payment"
	RenterActive          RenterStatus = "active"
	RenterPastDue         RenterStatus = "past_due"
	RenterRestricted      RenterStatus = "restricted"
	RenterSuspended       RenterStatus = "suspended"
	RenterClosed          RenterStatus = "closed"
)

// Renter is the paying party of the hosted service. Zero times mean never, an empty
// DepositAddress means none assigned, Credit is in the smallest unit of the currency.
type Renter struct {
	ID              int          `json:"id"`
	Email           string       `json:"email"`
	Handle          string       `json:"handle"`
	EmailVerifiedAt time.Time    `json:"emailVerifiedAt,omitzero"`
	Plan            string       `json:"plan"`
	NextPlan        string       `json:"nextPlan,omitempty"` // the plan a downgrade moves to when the period ends
	ConnectKey      string       `json:"connectKey,omitempty"`
	Status          RenterStatus `json:"status"`
	StatusSince     time.Time    `json:"statusSince"`
	Held            bool         `json:"held"` // the status is the operator's choice, which the billing run leaves alone
	BillingName     string       `json:"billingName"`
	BillingAddress  string       `json:"billingAddress"`
	Country         string       `json:"country"`
	TaxID           string       `json:"taxID,omitempty"`
	StripeCustomer  string       `json:"stripeCustomer,omitempty"`
	StripeMethod    string       `json:"stripeMethod,omitempty"`      // the payment method stored for later invoices
	StripeLabel     string       `json:"stripeMethodLabel,omitempty"` // the method as the renter knows it, such as "Visa ending in 4242"
	DepositIndex    uint64       `json:"depositIndex,omitempty"`
	DepositAddress  string       `json:"depositAddress,omitempty"`
	Credit          int64        `json:"credit"`
	TermsVersion    string       `json:"termsVersion"`
	TermsAcceptedAt time.Time    `json:"termsAcceptedAt,omitzero"`
	CreatedAt       time.Time    `json:"createdAt"`
	Notes           string       `json:"notes,omitempty"`
}

// TokenPurpose says what a mailed token lets its holder do.
type TokenPurpose string

const (
	TokenVerify TokenPurpose = "verify"
	TokenReset  TokenPurpose = "reset"
)

// NormalizeEmail folds an e-mail address to the form it is stored and looked up in.
func NormalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// isUniqueViolation reports whether the error is PostgreSQL refusing a duplicate.
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// SavePlan creates the plan or replaces its settings.
func (db *Database) SavePlan(p Plan) error {
	return db.txn(func(ctx context.Context, tx pgx.Tx) error {
		const query = `
			INSERT INTO plans (key, name, quota_bytes, price, max_members, max_workgroups, active)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (key) DO UPDATE SET
				name = EXCLUDED.name, quota_bytes = EXCLUDED.quota_bytes, price = EXCLUDED.price,
				max_members = EXCLUDED.max_members, max_workgroups = EXCLUDED.max_workgroups, active = EXCLUDED.active
		`
		if _, err := tx.Exec(ctx, query, p.Key, p.Name, p.QuotaBytes, p.Price, p.MaxMembers, p.MaxWorkgroups, p.Active); err != nil {
			return fmt.Errorf("failed to save the plan: %w", err)
		}
		return nil
	})
}

const planColumns = `key, name, quota_bytes, price, max_members, max_workgroups, active FROM plans`

// scanPlan reads a plan from a row of planColumns.
func scanPlan(row pgx.Row) (p Plan, err error) {
	err = row.Scan(&p.Key, &p.Name, &p.QuotaBytes, &p.Price, &p.MaxMembers, &p.MaxWorkgroups, &p.Active)
	return
}

// Plan is the plan with the key, or ErrNotFound.
func (db *Database) Plan(key string) (p Plan, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		p, err = scanPlan(tx.QueryRow(ctx, "SELECT "+planColumns+" WHERE key = $1", key))
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return fmt.Errorf("failed to find the plan: %w", err)
		}
		return nil
	})
	return
}

// Plans lists every plan, inactive ones included, cheapest first.
func (db *Database) Plans() (plans []Plan, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, "SELECT "+planColumns+" ORDER BY price, key")
		if err != nil {
			return fmt.Errorf("failed to list the plans: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			p, err := scanPlan(rows)
			if err != nil {
				return fmt.Errorf("failed to scan the plan: %w", err)
			}
			plans = append(plans, p)
		}
		return rows.Err()
	})
	return
}

// CreateRenter stores a new renter in the pending state with the password, which
// may be empty for a renter the operator creates, and returns it as stored.
func (db *Database) CreateRenter(r Renter, password string) (Renter, error) {
	r.Handle = strings.ToLower(r.Handle)
	if !handlePattern.MatchString(r.Handle) {
		return Renter{}, ErrInvalidHandle
	}
	r.Email = NormalizeEmail(r.Email)
	hash, err := hashRenterPassword(password)
	if err != nil {
		return Renter{}, err
	}
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		const query = `
			INSERT INTO renters (email, handle, password_hash, plan, billing_name, billing_address, country, tax_id, terms_version, terms_accepted_at, notes)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
			RETURNING id
		`
		var id int
		err := tx.QueryRow(ctx, query, r.Email, r.Handle, hash, r.Plan, r.BillingName, r.BillingAddress, strings.ToUpper(r.Country), r.TaxID, r.TermsVersion, nullTime(r.TermsAcceptedAt), r.Notes).Scan(&id)
		if isUniqueViolation(err) {
			return ErrRenterExists
		} else if err != nil {
			return fmt.Errorf("failed to create the renter: %w", err)
		}
		r, err = loadRenter(ctx, tx, "r.id = $1", id)
		return err
	})
	return r, err
}

// hashRenterPassword hashes a password for the renter area; an empty password
// hashes to nothing, which no login matches.
func hashRenterPassword(password string) (string, error) {
	if password == "" {
		return "", nil
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", fmt.Errorf("failed to hash the password: %w", err)
	}
	return string(hash), nil
}

// nullTime is the time as a parameter, NULL when it is zero.
func nullTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

const renterColumns = `
	r.id, r.email, r.handle, r.email_verified_at, r.plan, r.next_plan, r.connect_key, r.status, r.status_since, r.held,
	r.billing_name, r.billing_address, r.country, r.tax_id, r.stripe_customer, r.stripe_payment_method, r.stripe_method_label,
	COALESCE(r.deposit_index, 0), COALESCE(r.deposit_address, ''), r.credit,
	r.terms_version, r.terms_accepted_at, r.created_at, r.notes
	FROM renters r
`

// scanRenter reads a renter from a row of renterColumns.
func scanRenter(row pgx.Row) (r Renter, err error) {
	var verified, accepted *time.Time
	err = row.Scan(&r.ID, &r.Email, &r.Handle, &verified, &r.Plan, &r.NextPlan, &r.ConnectKey, &r.Status, &r.StatusSince, &r.Held,
		&r.BillingName, &r.BillingAddress, &r.Country, &r.TaxID, &r.StripeCustomer, &r.StripeMethod, &r.StripeLabel,
		&r.DepositIndex, &r.DepositAddress, &r.Credit,
		&r.TermsVersion, &accepted, &r.CreatedAt, &r.Notes)
	if verified != nil {
		r.EmailVerifiedAt = *verified
	}
	if accepted != nil {
		r.TermsAcceptedAt = *accepted
	}
	return
}

// loadRenter reads the one renter the WHERE clause selects, or ErrNotFound.
func loadRenter(ctx context.Context, tx pgx.Tx, where string, args ...any) (Renter, error) {
	r, err := scanRenter(tx.QueryRow(ctx, "SELECT "+renterColumns+" WHERE "+where, args...))
	if errors.Is(err, pgx.ErrNoRows) {
		return Renter{}, ErrNotFound
	} else if err != nil {
		return Renter{}, fmt.Errorf("failed to find the renter: %w", err)
	}
	return r, nil
}

// Renter is the renter with the ID, or ErrNotFound.
func (db *Database) Renter(id int) (r Renter, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		r, err = loadRenter(ctx, tx, "r.id = $1", id)
		return err
	})
	return
}

// RenterByEmail is the renter with the e-mail address, however spelled, or ErrNotFound.
func (db *Database) RenterByEmail(email string) (r Renter, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		r, err = loadRenter(ctx, tx, "r.email = $1", NormalizeEmail(email))
		return err
	})
	return
}

// RenterByHandle is the renter with the handle, or ErrNotFound.
func (db *Database) RenterByHandle(handle string) (r Renter, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		r, err = loadRenter(ctx, tx, "r.handle = $1", strings.ToLower(handle))
		return err
	})
	return
}

// Renters lists every renter, oldest first.
func (db *Database) Renters() (renters []Renter, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, "SELECT "+renterColumns+" ORDER BY r.id")
		if err != nil {
			return fmt.Errorf("failed to list the renters: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			r, err := scanRenter(rows)
			if err != nil {
				return fmt.Errorf("failed to scan the renter: %w", err)
			}
			renters = append(renters, r)
		}
		return rows.Err()
	})
	return
}

// UpdateRenter replaces the e-mail, plan, connect key, billing details, terms and
// notes; the status, credit, password, deposit address and Stripe fields have their own methods.
func (db *Database) UpdateRenter(r Renter) error {
	return db.txn(func(ctx context.Context, tx pgx.Tx) error {
		const query = `
			UPDATE renters SET
				email = $2, plan = $3, connect_key = $4, billing_name = $5, billing_address = $6, country = $7,
				tax_id = $8, terms_version = $9, terms_accepted_at = $10, notes = $11, next_plan = $12
			WHERE id = $1
		`
		tag, err := tx.Exec(ctx, query, r.ID, NormalizeEmail(r.Email), r.Plan, r.ConnectKey, r.BillingName, r.BillingAddress, strings.ToUpper(r.Country),
			r.TaxID, r.TermsVersion, nullTime(r.TermsAcceptedAt), r.Notes, r.NextPlan)
		if isUniqueViolation(err) {
			return ErrRenterExists
		} else if err != nil {
			return fmt.Errorf("failed to update the renter: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// SetRenterConnectKey records the indexd connect key the renter's workgroups connect under.
func (db *Database) SetRenterConnectKey(id int, key string) error {
	return db.txn(func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, "UPDATE renters SET connect_key = $2 WHERE id = $1", id, key)
		if err != nil {
			return fmt.Errorf("failed to set the renter's connect key: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// RenterMemberCount counts the accounts in all of the renter's workgroups.
func (db *Database) RenterMemberCount(id int) (n int, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		const query = `
			SELECT COUNT(*) FROM accounts a
			JOIN workgroups w ON w.id = a.workgroup
			WHERE w.renter = $1
		`
		if err := tx.QueryRow(ctx, query, id).Scan(&n); err != nil {
			return fmt.Errorf("failed to count the renter's members: %w", err)
		}
		return nil
	})
	return
}

// SetRenterStripe records the renter's customer at Stripe and the stored payment method with
// its label, apart from the rest so that no other update overwrites them from a stale copy.
func (db *Database) SetRenterStripe(id int, customer, method, label string) error {
	return db.txn(func(ctx context.Context, tx pgx.Tx) error {
		const query = "UPDATE renters SET stripe_customer = $2, stripe_payment_method = $3, stripe_method_label = $4 WHERE id = $1"
		tag, err := tx.Exec(ctx, query, id, customer, method, label)
		if err != nil {
			return fmt.Errorf("failed to set the renter's Stripe details: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// HoldRenter marks the renter's status as the operator's choice, or releases
// it to the billing run again.
func (db *Database) HoldRenter(id int, held bool) error {
	return db.txn(func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, "UPDATE renters SET held = $2 WHERE id = $1", id, held)
		if err != nil {
			return fmt.Errorf("failed to hold the renter: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// WorkgroupSuspended reports whether the workgroup, by its UUID, belongs to a
// suspended renter, whose members are refused at every login.
func (db *Database) WorkgroupSuspended(workgroup string) (suspended bool, err error) {
	u, err := uuid.Parse(workgroup)
	if err != nil {
		return false, nil
	}
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		const query = `
			SELECT r.status = $2 FROM workgroups w
			JOIN renters r ON r.id = w.renter
			WHERE w.uuid = $1
		`
		err := tx.QueryRow(ctx, query, u[:], RenterSuspended).Scan(&suspended)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		} else if err != nil {
			return fmt.Errorf("failed to check the workgroup's renter: %w", err)
		}
		return nil
	})
	return
}

// WorkgroupRestricted reports whether the workgroup belongs to a renter whose
// writes are refused: one restricted or suspended. A self-hosted workgroup never is.
func (db *Database) WorkgroupRestricted(workgroup int) (restricted bool, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		const query = `
			SELECT r.status IN ($2, $3) FROM workgroups w
			JOIN renters r ON r.id = w.renter
			WHERE w.id = $1
		`
		err := tx.QueryRow(ctx, query, workgroup, RenterRestricted, RenterSuspended).Scan(&restricted)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		} else if err != nil {
			return fmt.Errorf("failed to check the workgroup's renter: %w", err)
		}
		return nil
	})
	return
}

// SetRenterStatus moves the renter to the status, dating the move unless the
// renter is there already.
func (db *Database) SetRenterStatus(id int, status RenterStatus) error {
	return db.txn(func(ctx context.Context, tx pgx.Tx) error {
		const query = `
			UPDATE renters
			SET status = $2, status_since = CASE WHEN status = $2 THEN status_since ELSE NOW() END
			WHERE id = $1
		`
		tag, err := tx.Exec(ctx, query, id, status)
		if err != nil {
			return fmt.Errorf("failed to set the renter's status: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// VerifyRenterEmail records that the renter's e-mail address reached them, once.
func (db *Database) VerifyRenterEmail(id int) error {
	return db.txn(func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, "UPDATE renters SET email_verified_at = COALESCE(email_verified_at, NOW()) WHERE id = $1", id)
		if err != nil {
			return fmt.Errorf("failed to verify the renter's e-mail: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// SetRenterPassword replaces the renter's password for the renter area.
func (db *Database) SetRenterPassword(id int, password string) error {
	hash, err := hashRenterPassword(password)
	if err != nil {
		return err
	}
	return db.txn(func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, "UPDATE renters SET password_hash = $2 WHERE id = $1", id, hash)
		if err != nil {
			return fmt.Errorf("failed to set the renter's password: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// AuthenticateRenter returns the renter the e-mail address and password belong
// to, or ErrRenterLogin, which does not tell which of the two was wrong.
func (db *Database) AuthenticateRenter(email, password string) (r Renter, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		var hash string
		err := tx.QueryRow(ctx, "SELECT password_hash FROM renters WHERE email = $1", NormalizeEmail(email)).Scan(&hash)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrRenterLogin
		} else if err != nil {
			return fmt.Errorf("failed to find the renter: %w", err)
		}
		if hash == "" || bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil {
			return ErrRenterLogin
		}
		r, err = loadRenter(ctx, tx, "r.email = $1", NormalizeEmail(email))
		return err
	})
	return
}

// AssignDepositAddress gives the renter the next deposit address, derived from
// the next unused index by derive, once; a second call is ErrDepositAssigned.
func (db *Database) AssignDepositAddress(id int, derive func(index uint64) (string, error)) (r Renter, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		// One assignment at a time, so that two renters never derive the same index.
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext('sombrero_deposit'))"); err != nil {
			return fmt.Errorf("failed to lock the deposit addresses: %w", err)
		}
		var next uint64
		if err := tx.QueryRow(ctx, "SELECT COALESCE(MAX(deposit_index) + 1, 0) FROM renters").Scan(&next); err != nil {
			return fmt.Errorf("failed to find the next deposit index: %w", err)
		}
		address, err := derive(next)
		if err != nil {
			return err
		}
		const query = `
			UPDATE renters SET deposit_index = $2, deposit_address = $3
			WHERE id = $1 AND deposit_address IS NULL
		`
		tag, err := tx.Exec(ctx, query, id, int64(next), address)
		if err != nil {
			return fmt.Errorf("failed to assign the deposit address: %w", err)
		}
		if tag.RowsAffected() == 0 {
			if _, err := loadRenter(ctx, tx, "r.id = $1", id); err != nil {
				return err
			}
			return ErrDepositAssigned
		}
		r, err = loadRenter(ctx, tx, "r.id = $1", id)
		return err
	})
	return
}

// DepositAddresses maps every deposit address assigned to the renter holding it.
func (db *Database) DepositAddresses() (map[string]int, error) {
	addresses := map[string]int{}
	err := db.txn(func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, "SELECT deposit_address, id FROM renters WHERE deposit_address IS NOT NULL")
		if err != nil {
			return fmt.Errorf("failed to list the deposit addresses: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var address string
			var id int
			if err := rows.Scan(&address, &id); err != nil {
				return fmt.Errorf("failed to scan the deposit addresses: %w", err)
			}
			addresses[address] = id
		}
		return rows.Err()
	})
	return addresses, err
}

// AddCredit adds the amount, which may be negative, to the renter's credit;
// taking more than the renter holds is ErrInsufficientCredit.
func (db *Database) AddCredit(id int, amount int64) error {
	return db.txn(func(ctx context.Context, tx pgx.Tx) error {
		return addCredit(ctx, tx, id, amount)
	})
}

// addCredit is AddCredit within a transaction.
func addCredit(ctx context.Context, tx pgx.Tx, id int, amount int64) error {
	var credit int64
	err := tx.QueryRow(ctx, "SELECT credit FROM renters WHERE id = $1 FOR UPDATE", id).Scan(&credit)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return fmt.Errorf("failed to read the renter's credit: %w", err)
	}
	if credit+amount < 0 {
		return ErrInsufficientCredit
	}
	if _, err := tx.Exec(ctx, "UPDATE renters SET credit = credit + $2 WHERE id = $1", id, amount); err != nil {
		return fmt.Errorf("failed to change the renter's credit: %w", err)
	}
	return nil
}

// hashToken is how a mailed token is stored: nobody reading the table can use it.
func hashToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// CreateRenterToken makes a single-use token for the renter and the purpose,
// good for the duration, and returns it for the mail.
func (db *Database) CreateRenterToken(renter int, purpose TokenPurpose, ttl time.Duration) (string, error) {
	token, err := newToken()
	if err != nil {
		return "", err
	}
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		const query = `
			INSERT INTO renter_tokens (token_hash, renter, purpose, expires_at)
			VALUES ($1, $2, $3, $4)
		`
		if _, err := tx.Exec(ctx, query, hashToken(token), renter, purpose, time.Now().Add(ttl)); err != nil {
			return fmt.Errorf("failed to create the token: %w", err)
		}
		return nil
	})
	return token, err
}

// ConsumeRenterToken returns the renter a live token of the purpose was made
// for and deletes the token; anything else is ErrNotFound.
func (db *Database) ConsumeRenterToken(token string, purpose TokenPurpose) (r Renter, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		const query = `
			DELETE FROM renter_tokens
			WHERE token_hash = $1 AND purpose = $2 AND expires_at > NOW()
			RETURNING renter
		`
		var id int
		err := tx.QueryRow(ctx, query, hashToken(token), purpose).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return fmt.Errorf("failed to consume the token: %w", err)
		}
		r, err = loadRenter(ctx, tx, "r.id = $1", id)
		return err
	})
	return
}

// DropUnverifiedRenters deletes the pending renters whose verification token lapsed with no live
// one replacing it, freeing the address; run before the tokens expire, since the lapsed token marks a signup.
func (db *Database) DropUnverifiedRenters() (dropped int, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		const query = `
			DELETE FROM renters r WHERE r.status = $1 AND r.email_verified_at IS NULL
				AND EXISTS (SELECT 1 FROM renter_tokens t WHERE t.renter = r.id AND t.purpose = $2 AND t.expires_at <= NOW())
				AND NOT EXISTS (SELECT 1 FROM renter_tokens t WHERE t.renter = r.id AND t.expires_at > NOW())
		`
		tag, err := tx.Exec(ctx, query, RenterPending, TokenVerify)
		if err != nil {
			return fmt.Errorf("failed to drop the unverified renters: %w", err)
		}
		dropped = int(tag.RowsAffected())
		return nil
	})
	return
}

// ExpireRenterTokens drops the tokens past their time, and returns how many went.
func (db *Database) ExpireRenterTokens() (dropped int, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, "DELETE FROM renter_tokens WHERE expires_at <= NOW()")
		if err != nil {
			return fmt.Errorf("failed to expire the tokens: %w", err)
		}
		dropped = int(tag.RowsAffected())
		return nil
	})
	return
}
