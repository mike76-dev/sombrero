package stores

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"go.sia.tech/coreutils/wallet"
	"gopkg.in/yaml.v3"
)

// ServerMode describes the mode in which the server is running.
type ServerMode int

const (
	ModeNormal ServerMode = iota
	ModeLite
)

// String implements fmt.Stringer.
func (m ServerMode) String() string {
	switch m {
	case ModeNormal:
		return "normal"
	case ModeLite:
		return "lite"
	default:
		return "unknown"
	}
}

// MarshalYAML implements yaml.Marshaler.
func (m ServerMode) MarshalYAML() (any, error) {
	if m != ModeNormal && m != ModeLite {
		return nil, fmt.Errorf("unknown server mode: %d", m)
	}
	return m.String(), nil
}

// UnmarshalYAML implements yaml.Unmarshaler.
func (m *ServerMode) UnmarshalYAML(value *yaml.Node) error {
	var s string
	if err := value.Decode(&s); err != nil {
		return err
	}
	switch strings.ToLower(s) {
	case "", "normal":
		*m = ModeNormal
	case "lite":
		*m = ModeLite
	default:
		return fmt.Errorf("unknown server mode: %q", s)
	}
	return nil
}

// defaultAPIAddress is where the API listens when the config does not say.
const defaultAPIAddress = "127.0.0.1:9999"

// The abuse protection: how far back the counts look, and the limits where
// the config says nothing.
const (
	ProtectionWindow         = 10 * time.Minute
	DefaultMaxConnectionRate = 300
	DefaultMaxLoginFailures  = 20
)

// ConnectionRate is how many connections one address may open within
// ProtectionWindow, or a negative number where the rule is off.
func (c Config) ConnectionRate() int {
	if c.MaxConnectionRate == 0 {
		return DefaultMaxConnectionRate
	}
	return c.MaxConnectionRate
}

// LoginFailures is how many logins from one address may fail within
// ProtectionWindow, or a negative number where the rule is off.
func (c Config) LoginFailures() int {
	if c.MaxLoginFailures == 0 {
		return DefaultMaxLoginFailures
	}
	return c.MaxLoginFailures
}

// APIConfig lists the API-related fields.
type APIConfig struct {
	// Address is the address the API and the web UI listen on. It defaults
	// to localhost: the API administers the whole server, so it is not
	// exposed to the network unless it is asked for explicitly.
	Address  string `yaml:"address"`
	Password string `yaml:"password"`
}

// DatabaseConfig lists all the fields needed to connect to a PostgreSQL database.
type DatabaseConfig struct {
	Host     string `yaml:"host"`
	Port     int    `yaml:"port"`
	User     string `yaml:"user"`
	Password string `yaml:"password"`
	Database string `yaml:"database"`
	SSLMode  string `yaml:"sslMode"`
}

// String returns a connection string.
func (dc DatabaseConfig) String() string {
	return fmt.Sprintf("host=%s port=%d user=%s password=%s dbname=%s sslmode=%s", dc.Host, dc.Port, dc.User, dc.Password, dc.Database, dc.SSLMode)
}

// BufferAge is how long the data that does not fill a slab may sit in the
// database before it is uploaded anyway. The zero value means never: the data
// waits for as long as it takes for enough of it to accumulate, which keeps a
// partly filled slab from being paid for at the price of a full one.
type BufferAge time.Duration

// String implements fmt.Stringer.
func (a BufferAge) String() string {
	if a <= 0 {
		return "never"
	}
	return time.Duration(a).String()
}

// Duration returns the age as a time.Duration.
func (a BufferAge) Duration() time.Duration {
	return time.Duration(a)
}

// MarshalYAML implements yaml.Marshaler.
func (a BufferAge) MarshalYAML() (any, error) {
	return a.String(), nil
}

// UnmarshalYAML implements yaml.Unmarshaler.
func (a *BufferAge) UnmarshalYAML(value *yaml.Node) error {
	var s string
	if err := value.Decode(&s); err != nil {
		return err
	}

	s = strings.TrimSpace(s)
	switch strings.ToLower(s) {
	case "", "never":
		*a = 0
		return nil
	}

	d, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("unknown buffer age: %q", s)
	}
	if d < 0 {
		return fmt.Errorf("buffer age must not be negative: %q", s)
	}

	// A zero duration is the zero value, i.e. never.
	*a = BufferAge(d)
	return nil
}

// The defaults of the fragmentation monitor.
const (
	DefaultFragmentationCheck     = time.Hour
	DefaultFragmentationThreshold = 0.25
)

// CheckInterval is how often a periodic background check runs. Zero means the
// check's own default, and a negative value, which is what "never" reads as,
// turns it off.
type CheckInterval time.Duration

// String implements fmt.Stringer.
func (i CheckInterval) String() string {
	switch {
	case i < 0:
		return "never"
	case i == 0:
		return "default"
	default:
		return time.Duration(i).String()
	}
}

// Interval returns how often the check runs, falling back to def. A zero
// duration means it does not run at all.
func (i CheckInterval) Interval(def time.Duration) time.Duration {
	switch {
	case i < 0:
		return 0
	case i == 0:
		return def
	default:
		return time.Duration(i)
	}
}

// MarshalYAML implements yaml.Marshaler.
func (i CheckInterval) MarshalYAML() (any, error) {
	return i.String(), nil
}

// UnmarshalYAML implements yaml.Unmarshaler.
func (i *CheckInterval) UnmarshalYAML(value *yaml.Node) error {
	var s string
	if err := value.Decode(&s); err != nil {
		return err
	}

	s = strings.TrimSpace(s)
	switch strings.ToLower(s) {
	case "", "default":
		*i = 0
		return nil
	case "never", "off":
		*i = -1
		return nil
	}

	d, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("unknown duration: %q", s)
	}
	if d < 0 {
		return fmt.Errorf("a duration must not be negative: %q", s)
	}
	// Zero would read as the default rather than as what it says.
	if d == 0 {
		return fmt.Errorf("a duration of %q does not mean never, use \"never\" for that", s)
	}

	*i = CheckInterval(d)
	return nil
}

// IndexdConfig lists all parameters required to connect to an `indexd` node.
type IndexdConfig struct {
	Name        string `yaml:"appName"`
	Description string `yaml:"description"`
	LogoURL     string `yaml:"logoURL"`
	ServiceURL  string `yaml:"serviceURL"`
	SeedPhrase  string `yaml:"seedPhrase"`

	// The data of a file that does not fill a slab is kept in the database
	// until it can be packed into a full slab together with the data of other
	// files. MaxBufferAge is how long it may wait: past it, the leftover data
	// of a share is uploaded as an incomplete slab, however little there is.
	// Unset, it waits indefinitely, so that only full slabs are ever uploaded.
	MaxBufferAge BufferAge `yaml:"maxBufferAge,omitempty"`

	// Editing and deleting files leaves dead space behind in the slabs they
	// were packed into, and an upload that aged out before its slab was full
	// leaves the rest of it empty; both keep being paid for. These govern the
	// check that watches for it: how much of a slab may be dead space before
	// it is reported, as a fraction between 0 and 1, and how often to look.
	// Unset, both fall back to their defaults; a FragmentationCheck of "never"
	// turns the check off and leaves the API to report on demand.
	FragmentationThreshold float64       `yaml:"fragmentationThreshold,omitempty"`
	FragmentationCheck     CheckInterval `yaml:"fragmentationCheck,omitempty"`

	// Defragment has the check repack the slabs it reports, which frees the
	// dead space in them at the cost of uploading what is left in them again.
	// Unset, the check only reports.
	Defragment bool `yaml:"defragment,omitempty"`

	// MaxBufferedData caps the bytes all shares keep in the database waiting to be uploaded,
	// holding clients' writes back at the cap. Unset, nothing is capped.
	MaxBufferedData uint64 `yaml:"maxBufferedData,omitempty"`
}

// Fragmentation returns the monitor's settings with the defaults filled in. A
// zero interval means the monitor does not run.
func (c IndexdConfig) Fragmentation() (threshold float64, interval time.Duration, defragment bool) {
	threshold = c.FragmentationThreshold
	if threshold <= 0 {
		threshold = DefaultFragmentationThreshold
	}
	return threshold, c.FragmentationCheck.Interval(DefaultFragmentationCheck), c.Defragment
}

// Config lists the config fields.
// The defaults of the backups.
const (
	DefaultBackupInterval  = 15 * time.Minute
	DefaultBackupKeep      = 7
	DefaultBackupInlineCap = 256 << 10
	DefaultBackupBufferAge = 24 * time.Hour
)

// BackupConfig says whether and where catalogs of what the shares hold are
// written, for the server to be restored from without its database. It is off
// unless Enabled is set, since turning it on also has leftover data packed
// after DefaultBackupBufferAge where no MaxBufferAge says otherwise.
type BackupConfig struct {
	Enabled bool `yaml:"enabled,omitempty"`

	// Path is a folder on this machine the catalogs are written to, every
	// Interval. Empty leaves that tier off. A catalog holds the app keys of the
	// connections, so the folder is as sensitive as the database.
	Path     string        `yaml:"path,omitempty"`
	Interval CheckInterval `yaml:"interval,omitempty"`

	// NetworkInterval is how often a catalog is written into each share, as a
	// file of its own; "never" leaves that tier off. Unset, it is the buffer
	// age: the catalog reaches the network with the leftover data, and written
	// more often it would be pruned before it got there.
	NetworkInterval CheckInterval `yaml:"networkInterval,omitempty"`

	// Keep is how many catalogs are kept, per connection and tier.
	Keep int `yaml:"keep,omitempty"`

	// InlineCap is the largest piece of a file still waiting in the database
	// that a catalog carries in itself, in bytes, so that the file is complete.
	InlineCap uint64 `yaml:"inlineCap,omitempty"`
}

// Local returns how often a catalog is written to Path, or zero where that
// tier is off.
func (b BackupConfig) Local() time.Duration {
	if !b.Enabled || b.Path == "" {
		return 0
	}
	return b.Interval.Interval(DefaultBackupInterval)
}

// KeepCount returns how many catalogs are kept per connection and tier.
func (b BackupConfig) KeepCount() int {
	if b.Keep <= 0 {
		return DefaultBackupKeep
	}
	return b.Keep
}

// Inline returns the largest buffered piece a catalog carries in itself.
func (b BackupConfig) Inline() uint64 {
	if b.InlineCap == 0 {
		return DefaultBackupInlineCap
	}
	return b.InlineCap
}

// FilesConfig switches on the file API, which lets the accounts reach their
// shares over HTTP with the rights they hold over SMB. Off unless Enabled.
type FilesConfig struct {
	Enabled bool `yaml:"enabled,omitempty"`
}

// EditorConfig names the Collabora Online server that edits documents in the
// browser, which the file API serves to over WOPI. Off unless Collabora is set.
type EditorConfig struct {
	// Collabora is the address of the Collabora Online server, as the
	// browsers reach it.
	Collabora string `yaml:"collabora,omitempty"`

	// URL is the address of this server as Collabora reaches it; the address
	// the browser used where it is omitted.
	URL string `yaml:"url,omitempty"`
}

// The defaults of the versioning.
const (
	DefaultVersionGap     = 10 * time.Minute
	DefaultVersionSession = time.Hour
	DefaultVersionCount   = 10
	DefaultVersionAge     = 30 * 24 * time.Hour
)

// VersioningConfig keeps the previous contents of a file when it is replaced,
// for the clients to go back to. Off unless Enabled.
type VersioningConfig struct {
	Enabled bool `yaml:"enabled,omitempty"`

	// Gap is the pause between two saves by the same account that separates
	// editing sessions, each leaving one version; "never" keeps every save.
	Gap CheckInterval `yaml:"gap,omitempty"`

	// MaxSession is how long a session may run before a save leaves a version
	// anyway; "never" leaves one per session however long.
	MaxSession CheckInterval `yaml:"maxSession,omitempty"`

	// MaxVersions is how many versions of a file are kept, the oldest dropped first.
	MaxVersions int `yaml:"maxVersions,omitempty"`

	// MaxAge is how long a version is kept once replaced; "never" keeps them for good.
	MaxAge CheckInterval `yaml:"maxAge,omitempty"`
}

// Retention returns the rules with the defaults filled in. A zero gap keeps
// every save, a zero session length puts no cap, and a zero age keeps for good.
func (v VersioningConfig) Retention() (gap, session time.Duration, count int, age time.Duration) {
	count = v.MaxVersions
	if count <= 0 {
		count = DefaultVersionCount
	}
	return v.Gap.Interval(DefaultVersionGap), v.MaxSession.Interval(DefaultVersionSession), count, v.MaxAge.Interval(DefaultVersionAge)
}

// DefaultActivityRetention is how long the activity feed reaches back unless
// the config file says otherwise.
const DefaultActivityRetention = 90 * 24 * time.Hour

// ActivityConfig is the retention of the activity feed, which records what
// the accounts do on the shares.
type ActivityConfig struct {
	// Retention is how long an entry is kept; "never" keeps them for good.
	Retention CheckInterval `yaml:"retention,omitempty"`
}

type Config struct {
	Debug          bool       `yaml:"debug"`
	Mode           ServerMode `yaml:"mode"`
	MaxConnections int        `yaml:"maxConnections"`

	// MaxConnectionRate and MaxLoginFailures cap what one address may do within
	// ProtectionWindow; unset takes the default, below zero turns the rule off.
	MaxConnectionRate int `yaml:"maxConnectionRate,omitempty"`
	MaxLoginFailures  int `yaml:"maxLoginFailures,omitempty"`

	// Anonymous lets clients log in with no credentials at all. It is the
	// switch every share's own AllowAnonymous hangs off: with it unset, no
	// anonymous session is established in the first place, whatever the
	// shares are configured with.
	Anonymous bool `yaml:"anonymous,omitempty"`

	API      APIConfig      `yaml:"api"`
	Database DatabaseConfig `yaml:"database,omitempty"`
	Indexd   IndexdConfig   `yaml:"indexd,omitempty"`
	Backup   BackupConfig   `yaml:"backup,omitempty"`
	Files    FilesConfig    `yaml:"files,omitempty"`
	Editor   EditorConfig   `yaml:"editor,omitempty"`

	Versioning VersioningConfig `yaml:"versioning,omitempty"`
	Activity   ActivityConfig   `yaml:"activity,omitempty"`
	Service    ServiceConfig    `yaml:"service,omitempty"`
}

// ServiceConfig turns the server into a hosted service: renters on plans, each
// with an indexd connect key of their own, billed as Billing says.
type ServiceConfig struct {
	Enabled   bool   `yaml:"enabled"`
	PublicURL string `yaml:"publicURL,omitempty"`

	// Share is the indexd share every renter's workgroups connect to, and
	// TermsVersion names the terms a signup accepts, printed on the invoices.
	Share        string `yaml:"share"`
	TermsVersion string `yaml:"termsVersion,omitempty"`

	// Terms is the HTML file the renter area shows as the terms of service,
	// relative to the configuration directory unless absolute.
	Terms string `yaml:"terms,omitempty"`

	// Signup opens the renter area to new renters; it needs the PublicURL for the links in the mails.
	Signup bool `yaml:"signup,omitempty"`

	IndexdAdmin IndexdAdminConfig `yaml:"indexdAdmin"`
	Mail        MailConfig        `yaml:"mail"`
	Billing     BillingConfig     `yaml:"billing"`
	Wallet      WalletConfig      `yaml:"wallet"`
	Stripe      StripeConfig      `yaml:"stripe"`
}

// StripeConfig is the account online payments go through: the key the service
// calls with and the secret the webhooks are signed with; no key, no online payments.
type StripeConfig struct {
	SecretKey     string `yaml:"secretKey,omitempty"`
	WebhookSecret string `yaml:"webhookSecret,omitempty"`
}

// Enabled says whether online payments are offered.
func (s StripeConfig) Enabled() bool { return s.SecretKey != "" }

// WalletConfig is how Siacoin payments are received: the walletd to watch with, its watch-only
// wallet the deposit addresses go into, and the seed they derive from; no address, no Siacoin.
type WalletConfig struct {
	Address  string `yaml:"address,omitempty"`
	Password string `yaml:"password,omitempty"`
	WalletID string `yaml:"walletID,omitempty"`
	Seed     string `yaml:"seed,omitempty"`

	// A payment unlocks the service at UnlockConfirmations and is final at FinalConfirmations; a
	// quote holds for QuoteWindow at a rate no older than RateStaleAfter, settled within Tolerance percent.
	UnlockConfirmations uint64  `yaml:"unlockConfirmations,omitempty"`
	FinalConfirmations  uint64  `yaml:"finalConfirmations,omitempty"`
	RateStaleAfter      Period  `yaml:"rateStaleAfter,omitempty"`
	QuoteWindow         Period  `yaml:"quoteWindow,omitempty"`
	Tolerance           float64 `yaml:"tolerance,omitempty"`
}

// The wallet's defaults where the config names none.
const (
	DefaultUnlockConfirmations uint64 = 1
	DefaultFinalConfirmations  uint64 = 6
	DefaultRateStaleAfter             = time.Hour
	DefaultQuoteWindow                = 30 * time.Minute
	DefaultTolerance                  = 1.0
)

// Enabled says whether Siacoin payments are offered.
func (w WalletConfig) Enabled() bool { return w.Address != "" }

// Confirmations is the pair of confirmation counts, with the defaults filled in.
func (w WalletConfig) Confirmations() (unlock, final uint64) {
	unlock, final = w.UnlockConfirmations, w.FinalConfirmations
	if unlock == 0 {
		unlock = DefaultUnlockConfirmations
	}
	if final == 0 {
		final = DefaultFinalConfirmations
	}
	return
}

// ToleranceOrDefault is the tolerance in percent, with the default filled in.
func (w WalletConfig) ToleranceOrDefault() float64 {
	if w.Tolerance == 0 {
		return DefaultTolerance
	}
	return w.Tolerance
}

// check refuses a wallet that cannot derive or register addresses.
func (w WalletConfig) check() error {
	if !w.Enabled() {
		return nil
	}
	var seed [32]byte
	switch {
	case w.WalletID == "":
		return errors.New("the wallet needs the walletID of the watch-only wallet at walletd")
	case wallet.SeedFromPhrase(&seed, w.Seed) != nil:
		return errors.New("the wallet needs the recovery phrase of the receiving wallet as seed")
	case w.Tolerance < 0 || w.Tolerance >= 100:
		return fmt.Errorf("the wallet's tolerance is a percentage, got %v", w.Tolerance)
	case func() bool { unlock, final := w.Confirmations(); return unlock > final }():
		return errors.New("the wallet's unlockConfirmations cannot exceed its finalConfirmations")
	}
	return nil
}

// MailConfig is the mailbox the service sends from. With no host, the mails go
// to the log instead, which is for trying the service out and nothing else.
type MailConfig struct {
	Host     string `yaml:"host,omitempty"`
	Port     int    `yaml:"port,omitempty"`
	User     string `yaml:"user,omitempty"`
	Password string `yaml:"password,omitempty"`
	From     string `yaml:"from,omitempty"`
}

// DefaultMailPort is the submission port, used where the config names none.
const DefaultMailPort = 587

// IndexdAdminConfig is where the operator's indexd answers its admin API.
type IndexdAdminConfig struct {
	Address  string `yaml:"address"`
	Password string `yaml:"password"`
}

// The default periods of the billing cycle: an invoice is issued LeadTime before its
// period, a renter keeps full access for Grace after it is overdue, and so on.
const (
	DefaultLeadTime    = 7 * 24 * time.Hour
	DefaultGrace       = 7 * 24 * time.Hour
	DefaultRestriction = 14 * 24 * time.Hour
	DefaultRetention   = 60 * 24 * time.Hour
)

// BillingConfig is how renters are invoiced: the currency, the periods of the
// dunning ladder, what the invoices say about the issuer, and the tax rule.
type BillingConfig struct {
	// Currency is the ISO 4217 code prices and invoices are in.
	Currency string `yaml:"currency"`

	// LeadTime is how long before a period its invoice is issued; Grace, Restriction
	// and Retention are how long an overdue renter stays active, restricted and suspended.
	LeadTime    Period `yaml:"leadTime,omitempty"`
	Grace       Period `yaml:"grace,omitempty"`
	Restriction Period `yaml:"restriction,omitempty"`
	Retention   Period `yaml:"retention,omitempty"`

	// Issuer is the operator's name, address and tax identifiers as printed on
	// the invoices, line by line.
	Issuer string `yaml:"issuer,omitempty"`

	Tax TaxConfig `yaml:"tax"`
}

// TaxConfig is the tax rule the invoices follow; the code knows rates and notes,
// and whoever advises the operator on tax fills them in.
type TaxConfig struct {
	// Exempt charges no tax on any invoice and prints ExemptNote on every one.
	Exempt     bool   `yaml:"exempt,omitempty"`
	ExemptNote string `yaml:"exemptNote,omitempty"`

	// Home is the operator's country; Rates are percentages by country. A country without
	// one is charged OtherRate with OtherNote, or the home rate where OtherRate is not set.
	Home      string             `yaml:"home,omitempty"`
	Rates     map[string]float64 `yaml:"rates,omitempty"`
	OtherRate *float64           `yaml:"otherRate,omitempty"`
	OtherNote string             `yaml:"otherNote,omitempty"`

	// A business customer with a tax ID in a country of BusinessArea other than
	// Home pays no tax and is told why by BusinessNote.
	BusinessArea []string `yaml:"businessArea,omitempty"`
	BusinessNote string   `yaml:"businessNote,omitempty"`
}

// Period is a positive duration in the config; unset takes a default.
type Period time.Duration

// Or is the period, or def where it is unset.
func (p Period) Or(def time.Duration) time.Duration {
	if p <= 0 {
		return def
	}
	return time.Duration(p)
}

// MarshalYAML implements yaml.Marshaler.
func (p Period) MarshalYAML() (any, error) {
	return time.Duration(p).String(), nil
}

// UnmarshalYAML implements yaml.Unmarshaler.
func (p *Period) UnmarshalYAML(value *yaml.Node) error {
	var s string
	if err := value.Decode(&s); err != nil {
		return err
	}
	d, err := time.ParseDuration(strings.TrimSpace(s))
	if err != nil || d <= 0 {
		return fmt.Errorf("a period is a positive duration such as 168h, got %q", s)
	}
	*p = Period(d)
	return nil
}

// BufferAge is how long the leftover data of a share may wait: what MaxBufferAge
// says, or DefaultBackupBufferAge where it says nothing and the share is backed
// up, since a backup can only promise what has reached the network.
func (c Config) BufferAge(backedUp bool) time.Duration {
	if c.Indexd.MaxBufferAge == 0 && c.Backup.Enabled && backedUp {
		return DefaultBackupBufferAge
	}
	return c.Indexd.MaxBufferAge.Duration()
}

// NetworkBackup returns how often a catalog is written into each share, or
// zero where that tier is off. Unset, the interval is the buffer age.
func (c Config) NetworkBackup() time.Duration {
	if !c.Backup.Enabled {
		return 0
	}
	return c.Backup.NetworkInterval.Interval(c.BufferAge(true))
}

// ReadConfig tries to read the config from the specified directory.
func ReadConfig(dir string) (cfg Config, err error) {
	path := filepath.Join(dir, "sombrero.yml")
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()

	dec := yaml.NewDecoder(f)
	dec.KnownFields(true)

	if err = dec.Decode(&cfg); err != nil {
		return
	}

	// An unset address must not fall back to binding every interface.
	if cfg.API.Address == "" {
		cfg.API.Address = defaultAPIAddress
	}
	if t := cfg.Service.Terms; t != "" && !filepath.IsAbs(t) {
		cfg.Service.Terms = filepath.Join(dir, t)
	}

	// Below zero reports every slab there is, above one reports none.
	if t := cfg.Indexd.FragmentationThreshold; t < 0 || t > 1 {
		err = fmt.Errorf("fragmentationThreshold must be a fraction between 0 and 1, got %v", t)
		return
	}

	if cfg.Backup.Enabled {
		switch {
		case cfg.Mode == ModeLite:
			err = fmt.Errorf("backups need the Normal mode: the Lite mode has no database to back up")
		case cfg.Backup.Local() == 0 && cfg.NetworkBackup() == 0:
			err = fmt.Errorf("backups are enabled, but neither a path nor a networkInterval is set")
		case cfg.Backup.Keep < 0:
			err = fmt.Errorf("keep must be at least 1, got %d", cfg.Backup.Keep)
		}
		if err != nil {
			return
		}
	}

	// Per-folder rights live in the database, which the Lite mode has none of.
	if cfg.Files.Enabled && cfg.Mode == ModeLite {
		err = fmt.Errorf("the file API needs the Normal mode: the Lite mode has no folder rights to serve it with")
		return
	}

	if cfg.Versioning.Enabled {
		switch {
		case cfg.Mode == ModeLite:
			err = fmt.Errorf("versioning needs the Normal mode: the Lite mode has no database to keep versions in")
		case cfg.Versioning.MaxVersions < 0:
			err = fmt.Errorf("maxVersions must be at least 1, got %d", cfg.Versioning.MaxVersions)
		}
		if err != nil {
			return
		}
	}

	if cfg.Service.Enabled {
		switch {
		case cfg.Mode == ModeLite:
			err = fmt.Errorf("the service needs the Normal mode: the Lite mode has no database to keep renters in")
		case cfg.Service.Share == "":
			err = fmt.Errorf("the service needs a share for the renters to connect to")
		case !currencyPattern.MatchString(cfg.Service.Billing.Currency):
			err = fmt.Errorf("the service needs a billing currency as a three-letter ISO 4217 code, got %q", cfg.Service.Billing.Currency)
		case cfg.Service.IndexdAdmin.Address == "":
			err = fmt.Errorf("the service needs the address of the indexd admin API")
		case cfg.Service.Signup && cfg.Service.PublicURL == "":
			err = fmt.Errorf("the signup needs the service's publicURL for the links in the mails")
		case cfg.Service.Mail.Host != "" && cfg.Service.Mail.From == "":
			err = fmt.Errorf("the mail settings need a from address")
		case cfg.Service.Mail.Host != "" && cfg.Service.PublicURL == "":
			err = fmt.Errorf("the mail settings need the service's publicURL for the links in the mails")
		case cfg.Service.Mail.Port < 0 || cfg.Service.Mail.Port > 65535:
			err = fmt.Errorf("the mail port must be between 1 and 65535, got %d", cfg.Service.Mail.Port)
		case cfg.Service.Terms != "" && !readable(cfg.Service.Terms):
			err = fmt.Errorf("the terms file %s cannot be read", cfg.Service.Terms)
		default:
			err = cfg.Service.Billing.Tax.check()
		}
		if err == nil {
			err = cfg.Service.Wallet.check()
		}
		if err == nil && cfg.Service.Stripe.Enabled() {
			switch {
			case cfg.Service.Stripe.WebhookSecret == "":
				err = errors.New("the stripe settings need the webhookSecret the events are signed with")
			case cfg.Service.PublicURL == "":
				err = errors.New("card payments need the service's publicURL for the return from the checkout")
			}
		}
		if err != nil {
			return
		}
	}

	return
}

// readable reports whether the file can be opened for reading.
func readable(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	f.Close()
	return true
}

// check refuses a tax rule that cannot say what to charge.
func (t TaxConfig) check() error {
	if t.Exempt {
		return nil
	}
	if !countryCodePattern.MatchString(t.Home) {
		return fmt.Errorf("the tax rule needs the operator's country as a two-letter code in home, got %q", t.Home)
	}
	if _, ok := t.Rates[t.Home]; !ok {
		return fmt.Errorf("the tax rule needs a rate for the home country %s", t.Home)
	}
	for country, rate := range t.Rates {
		if !countryCodePattern.MatchString(country) || rate < 0 || rate >= 100 {
			return fmt.Errorf("tax rates are percentages by two-letter country code, got %q: %v", country, rate)
		}
	}
	if t.OtherRate != nil && (*t.OtherRate < 0 || *t.OtherRate >= 100) {
		return fmt.Errorf("the tax rate for other countries is a percentage, got %v", *t.OtherRate)
	}
	for _, country := range t.BusinessArea {
		if !countryCodePattern.MatchString(country) {
			return fmt.Errorf("the business area is a list of two-letter country codes, got %q", country)
		}
	}
	return nil
}

// currencyPattern is what an ISO 4217 currency code looks like, and
// countryCodePattern an ISO 3166-1 country code.
var (
	currencyPattern    = regexp.MustCompile(`^[A-Z]{3}$`)
	countryCodePattern = regexp.MustCompile(`^[A-Z]{2}$`)
)

// SaveConfig saves the config to the specified directory.
func SaveConfig(cfg Config, dir string) error {
	path := filepath.Join(dir, "sombrero.yml")
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()

	enc := yaml.NewEncoder(f)
	enc.SetIndent(2)
	if err := enc.Encode(cfg); err != nil {
		return fmt.Errorf("failed to encode config file: %v", err)
	} else if err := f.Sync(); err != nil {
		return fmt.Errorf("failed to sync file: %v", err)
	} else if err := f.Close(); err != nil {
		return fmt.Errorf("failed to close file: %v", err)
	}

	return nil
}
