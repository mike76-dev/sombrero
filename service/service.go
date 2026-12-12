package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/mike76-dev/sombrero/stores"
	"go.sia.tech/core/types"
	"go.sia.tech/indexd/accounts"
	sdk "go.sia.tech/siastorage"
)

var (
	// ErrWorkgroupLimit is returned when the plan allows no further workgroup.
	ErrWorkgroupLimit = errors.New("the plan allows no further workgroup")
	// ErrMemberLimit is returned when the plan allows no further member.
	ErrMemberLimit = errors.New("the plan allows no further member")
	// ErrInvalidSuffix is returned for a workgroup suffix outside 1 to 20 characters of a-z0-9.
	ErrInvalidSuffix = errors.New("a workgroup suffix is 1 to 20 lower-case letters and digits")
	// ErrPlanTooSmall is returned when a renter has more workgroups or members than a plan allows.
	ErrPlanTooSmall = errors.New("the renter has more workgroups or members than the plan allows")
	// ErrShareUnavailable is returned when the service's share is missing or not an indexd share.
	ErrShareUnavailable = errors.New("the service's share is not an indexd share")
)

// suffixPattern is what the part of a workgroup name after the handle may be.
var suffixPattern = regexp.MustCompile(`^[a-z0-9]{1,20}$`)

// preAuthorizedKeyLife is how long a pre-authorized key is good for; one connection
// is made with it right away, so it only has to outlive a slow registration.
const preAuthorizedKeyLife = 10 * time.Minute

// Connector registers with the indexer at serverName using a pre-authorized key
// and returns the app key the connection derived, with the SDK it built, if any.
type Connector interface {
	Connect(ctx context.Context, serverName string, preAuthorized types.PrivateKey) (types.PrivateKey, *sdk.SDK, error)
}

// Offers takes an SDK that is already authorized for a workgroup, so that the
// connection being made reuses it; the running server implements it.
type Offers interface {
	OfferSDK(wg stores.Workgroup, share stores.Share, sdkClient *sdk.SDK)
	DiscardSDK(wg stores.Workgroup, share stores.Share)
}

// Service manages renters: plans as indexd quotas, renters as connect keys,
// their workgroups' connections to the share, and their invoices.
type Service struct {
	store   *stores.Database
	indexd  Admin
	connect Connector
	offers  Offers
	cfg     stores.ServiceConfig
	appID   types.Hash256
	mailer  Mailer

	// The receiving wallet, where Siacoin is offered, and the last exchange rate known.
	wallet  Wallet
	seed    [32]byte
	rateMu  sync.Mutex
	rate    float64
	ratedAt time.Time

	stripe Stripe // where cards are offered
}

// New returns a service on the store and the indexd admin API, connecting the
// renters' workgroups to the configured share as the app with the ID. offers may be nil.
func New(store *stores.Database, indexd Admin, connector Connector, offers Offers, cfg stores.ServiceConfig, appID types.Hash256) *Service {
	s := &Service{store: store, indexd: indexd, connect: connector, offers: offers, cfg: cfg, appID: appID, mailer: NewMailer(cfg.Mail)}
	if cfg.Wallet.Enabled() {
		// The config refused a phrase that does not parse.
		s.SetWallet(NewWalletd(cfg.Wallet), cfg.Wallet.Seed)
	}
	if cfg.Stripe.Enabled() {
		s.stripe = NewStripeAPI(cfg.Stripe.SecretKey)
	}
	return s
}

// SetMailer replaces how the mails go out.
func (s *Service) SetMailer(m Mailer) {
	s.mailer = m
}

// SDKConnector connects with the siastorage SDK.
type SDKConnector struct {
	Meta sdk.AppMetadata
	Seed string
}

// registerTimeout bounds a registration with a pre-authorized key, which waits for nobody.
const registerTimeout = 2 * time.Minute

// Connect registers at the indexer and returns the app key with the warmed-up SDK.
func (c *SDKConnector) Connect(ctx context.Context, serverName string, preAuthorized types.PrivateKey) (types.PrivateKey, *sdk.SDK, error) {
	builder, err := sdk.NewBuilder(serverName, c.Meta)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to prepare for the indexer: %w", err)
	}
	defer builder.Close()
	ctx, cancel := context.WithTimeout(ctx, registerTimeout)
	defer cancel()
	inst, err := builder.ConnectPreAuthorized(ctx, preAuthorized, c.Seed)
	if err != nil {
		return nil, nil, fmt.Errorf("the indexer did not accept the pre-authorized key: %w", err)
	}
	return inst.AppKey(), inst, nil
}

// SyncPlan writes the plan to indexd as the quota of its key, keeping the funding
// target the quota had, or taking the default quota's for a new one.
func (s *Service) SyncPlan(ctx context.Context, plan stores.Plan) error {
	q, err := s.indexd.Quota(ctx, plan.Key)
	if errors.Is(err, ErrNotFound) {
		q, err = s.indexd.Quota(ctx, "default")
		if err != nil {
			return fmt.Errorf("no quota to take the funding target from: %w", err)
		}
	} else if err != nil {
		return err
	}
	fund := q.FundTargetBytes
	return s.indexd.PutQuota(ctx, plan.Key, accounts.PutQuotaRequest{
		Description:     plan.Name,
		MaxPinnedData:   uint64(plan.QuotaBytes),
		TotalUses:       plan.MaxWorkgroups,
		FundTargetBytes: &fund,
	})
}

// SavePlan writes the plan to indexd and then to the store.
func (s *Service) SavePlan(ctx context.Context, plan stores.Plan) error {
	if err := s.SyncPlan(ctx, plan); err != nil {
		return err
	}
	return s.store.SavePlan(plan)
}

// EnsureConnectKey gives the renter a connect key under their plan's quota if
// they have none yet, and returns the renter with it.
func (s *Service) EnsureConnectKey(ctx context.Context, r stores.Renter) (stores.Renter, error) {
	if r.ConnectKey != "" {
		return r, nil
	}
	key, err := s.indexd.CreateConnectKey(ctx, accounts.AppConnectKeyRequest{Description: r.Handle, Quota: r.Plan})
	if err != nil {
		return r, fmt.Errorf("failed to create the connect key: %w", err)
	}
	if err := s.store.SetRenterConnectKey(r.ID, key.Key); err != nil {
		return r, err
	}
	r.ConnectKey = key.Key
	return r, nil
}

// ChangePlan moves the renter and their connect key to the plan, unless they
// already have more workgroups or members than it allows.
func (s *Service) ChangePlan(ctx context.Context, r stores.Renter, plan string) (stores.Renter, error) {
	p, err := s.store.Plan(plan)
	if err != nil {
		return r, err
	}
	if err := s.fits(r, p); err != nil {
		return r, err
	}
	if r.ConnectKey != "" {
		if err := s.indexd.UpdateConnectKey(ctx, accounts.AppConnectKeyRequest{Key: r.ConnectKey, Description: r.Handle, Quota: p.Key}); err != nil {
			return r, fmt.Errorf("failed to move the connect key: %w", err)
		}
	}
	r.Plan, r.NextPlan = p.Key, ""
	if err := s.store.UpdateRenter(r); err != nil {
		return r, err
	}
	return r, nil
}

// fits is ErrPlanTooSmall where the renter has more workgroups or members than the plan allows.
func (s *Service) fits(r stores.Renter, p stores.Plan) error {
	wgs, err := s.store.RenterWorkgroups(r.ID)
	if err != nil {
		return err
	}
	members, err := s.store.RenterMemberCount(r.ID)
	if err != nil {
		return err
	}
	if len(wgs) > p.MaxWorkgroups || members > p.MaxMembers {
		return ErrPlanTooSmall
	}
	return nil
}

// limits is the renter's plan with the limits they may use up: those of the plan
// they are moving down to, where one is pending, so that the move cannot fail.
func (s *Service) limits(r stores.Renter) (stores.Plan, error) {
	plan, err := s.store.Plan(r.Plan)
	if err != nil || r.NextPlan == "" {
		return plan, err
	}
	next, err := s.store.Plan(r.NextPlan)
	if err != nil {
		return plan, err
	}
	plan.MaxWorkgroups = min(plan.MaxWorkgroups, next.MaxWorkgroups)
	plan.MaxMembers = min(plan.MaxMembers, next.MaxMembers)
	return plan, nil
}

// WorkgroupName is the name of the renter's workgroup with the suffix: the handle
// alone for an empty suffix, the handle, a hyphen and the suffix otherwise.
func WorkgroupName(handle, suffix string) (string, error) {
	suffix = strings.ToLower(suffix)
	if suffix == "" {
		return handle, nil
	}
	if !suffixPattern.MatchString(suffix) {
		return "", ErrInvalidSuffix
	}
	return handle + "-" + suffix, nil
}

// CreateWorkgroup makes the renter a workgroup named by the suffix, connected to the share,
// with its first member where a username is given; a failure undoes what was made.
func (s *Service) CreateWorkgroup(ctx context.Context, r stores.Renter, suffix, username, password string) (stores.Workgroup, error) {
	name, err := WorkgroupName(r.Handle, suffix)
	if err != nil {
		return stores.Workgroup{}, err
	}
	plan, err := s.limits(r)
	if err != nil {
		return stores.Workgroup{}, err
	}
	wgs, err := s.store.RenterWorkgroups(r.ID)
	if err != nil {
		return stores.Workgroup{}, err
	}
	if len(wgs) >= plan.MaxWorkgroups {
		return stores.Workgroup{}, ErrWorkgroupLimit
	}
	if username != "" {
		if username, err = checkMember(username, password); err != nil {
			return stores.Workgroup{}, err
		}
		if err := s.checkMemberLimit(r, plan); err != nil {
			return stores.Workgroup{}, err
		}
	}
	share, err := s.indexdShare()
	if err != nil {
		return stores.Workgroup{}, err
	}
	if r, err = s.EnsureConnectKey(ctx, r); err != nil {
		return stores.Workgroup{}, err
	}

	wg := stores.Workgroup{UUID: uuid.New(), Name: name, Renter: r.ID}
	if err := s.store.AddWorkgroup(wg); err != nil {
		return stores.Workgroup{}, err
	}
	if wg, err = s.store.FindWorkgroup(wg.UUID); err != nil {
		return stores.Workgroup{}, err
	}
	undo := func() {
		if err := s.store.RemoveWorkgroup(wg); err != nil {
			log.Printf("failed to undo the workgroup %s: %v", wg.Name, err)
		}
	}

	if username != "" {
		if err := s.store.AddAccount(stores.Account{Username: username, Password: password, Workgroup: wg.UUID.String()}); err != nil {
			undo()
			return stores.Workgroup{}, err
		}
	}
	if err := s.connectWorkgroup(ctx, r, wg, share); err != nil {
		undo()
		return stores.Workgroup{}, err
	}
	if username != "" {
		if err := s.grantShare(share, wg, username); err != nil {
			// The connection made an account at the indexer, which goes with the workgroup.
			if err := s.RemoveWorkgroup(ctx, wg); err != nil {
				log.Printf("failed to undo the workgroup %s: %v", wg.Name, err)
			}
			return stores.Workgroup{}, err
		}
	}
	return wg, nil
}

// Provision gives a renter who has paid for the first time the connect key and the first
// workgroup, named after the handle and empty; one who has a workgroup already is left alone.
func (s *Service) Provision(ctx context.Context, r stores.Renter) error {
	wgs, err := s.store.RenterWorkgroups(r.ID)
	if err != nil {
		return err
	}
	if len(wgs) > 0 {
		return nil
	}
	if _, err := s.CreateWorkgroup(ctx, r, "", "", ""); err != nil {
		return fmt.Errorf("failed to provision the first workgroup: %w", err)
	}
	log.Printf("Service: provisioned the workgroup %s for renter %s", r.Handle, r.Handle)
	return nil
}

// usernamePattern is what a member's username may be: it is typed into SMB
// clients and into the library, and separates from the workgroup by \, / and @.
var usernamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

// checkMember folds the username and refuses one that is malformed, or a password too short.
func checkMember(username, password string) (string, error) {
	username = strings.ToLower(strings.TrimSpace(username))
	if !usernamePattern.MatchString(username) {
		return "", ValidationError("a username is 1 to 32 lower-case letters, digits, dots, hyphens and underscores, starting with a letter or digit")
	}
	if err := checkPassword(password); err != nil {
		return "", err
	}
	return username, nil
}

// AddMember adds an account to the renter's workgroup with full rights on the
// share, within the plan's member limit.
func (s *Service) AddMember(r stores.Renter, wg stores.Workgroup, username, password string) error {
	username, err := checkMember(username, password)
	if err != nil {
		return err
	}
	plan, err := s.limits(r)
	if err != nil {
		return err
	}
	if err := s.checkMemberLimit(r, plan); err != nil {
		return err
	}
	share, err := s.indexdShare()
	if err != nil {
		return err
	}
	if err := s.store.AddAccount(stores.Account{Username: username, Password: password, Workgroup: wg.UUID.String()}); err != nil {
		return err
	}
	return s.grantShare(share, wg, username)
}

// Members lists the accounts of the workgroup, which the renter sees by name only.
func (s *Service) Members(wg stores.Workgroup) ([]string, error) {
	accs, err := s.store.FindAccounts(wg.UUID.String())
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(accs))
	for _, acc := range accs {
		names = append(names, acc.Username)
	}
	return names, nil
}

// RemoveMember deletes the account from the workgroup, with the files it owned.
func (s *Service) RemoveMember(wg stores.Workgroup, username string) error {
	return s.store.RemoveAccount(username, wg.UUID.String())
}

// SetMemberPassword gives the account a new password.
func (s *Service) SetMemberPassword(wg stores.Workgroup, username, password string) error {
	if err := checkPassword(password); err != nil {
		return err
	}
	return s.store.SetAccountPassword(username, wg.UUID.String(), password)
}

// checkMemberLimit refuses one more member when the plan has no room for it.
func (s *Service) checkMemberLimit(r stores.Renter, plan stores.Plan) error {
	members, err := s.store.RenterMemberCount(r.ID)
	if err != nil {
		return err
	}
	if members >= plan.MaxMembers {
		return ErrMemberLimit
	}
	return nil
}

// indexdShare is the share the renters connect to, which has to be an indexd one.
func (s *Service) indexdShare() (stores.Share, error) {
	share, err := s.store.GetShare(s.cfg.Share)
	if err != nil {
		return stores.Share{}, err
	}
	if share.Name == "" || share.Type != "indexd" {
		return stores.Share{}, ErrShareUnavailable
	}
	return share, nil
}

// connectWorkgroup registers the workgroup with the indexer through a pre-authorized
// key bound to the renter's connect key, and stores the connection.
func (s *Service) connectWorkgroup(ctx context.Context, r stores.Renter, wg stores.Workgroup, share stores.Share) error {
	key := types.GeneratePrivateKey()
	appID := s.appID
	req := accounts.PreAuthorizedKeyRequest{
		ConnectKey:   r.ConnectKey,
		Expiration:   time.Now().Add(preAuthorizedKeyLife),
		TotalUses:    1,
		AllowedAppID: &appID,
	}
	req.Sign(key)
	if _, err := s.indexd.AddPreAuthorizedKey(ctx, req); err != nil {
		return fmt.Errorf("failed to pre-authorize the connection: %w", err)
	}
	appKey, inst, err := s.connect.Connect(ctx, share.ServerName, key)
	if err != nil {
		return err
	}
	if inst != nil {
		if s.offers != nil {
			s.offers.OfferSDK(wg, share, inst)
			defer s.offers.DiscardSDK(wg, share)
		} else if err := inst.Close(); err != nil {
			log.Printf("failed to close the registered SDK: %v", err)
		}
	}
	return s.store.AddConnection(wg, share, appKey)
}

// grantShare gives the account full rights on the share.
func (s *Service) grantShare(share stores.Share, wg stores.Workgroup, username string) error {
	acc, err := s.store.FindAccount(username, wg.UUID.String())
	if err != nil {
		return err
	}
	return s.store.SetAccessRights(stores.AccessRights{
		ShareName: share.Name, AccountID: acc.ID,
		ReadAccess: true, WriteAccess: true, DeleteAccess: true, ExecuteAccess: true,
	})
}

// RemoveWorkgroup deletes the workgroup's account at the indexer, which releases
// its pinned data, and then the workgroup with its members.
func (s *Service) RemoveWorkgroup(ctx context.Context, wg stores.Workgroup) error {
	share, err := s.store.GetShare(s.cfg.Share)
	if err != nil {
		return err
	}
	connected, appKey, err := s.store.IsConnected(wg, share)
	if err != nil {
		return err
	}
	if connected && len(appKey) > 0 {
		if err := s.indexd.DeleteAccount(ctx, AccountOf(appKey)); err != nil && !errors.Is(err, ErrNotFound) {
			return fmt.Errorf("failed to delete the account of %s: %w", wg.Name, err)
		}
	}
	return s.store.RemoveWorkgroup(wg)
}

// CloseRenter removes the renter's workgroups with their accounts at the indexer,
// then their connect key, and marks the renter closed.
func (s *Service) CloseRenter(ctx context.Context, r stores.Renter) error {
	wgs, err := s.store.RenterWorkgroups(r.ID)
	if err != nil {
		return err
	}
	for _, wg := range wgs {
		if err := s.RemoveWorkgroup(ctx, wg); err != nil {
			return err
		}
	}
	if r.ConnectKey != "" {
		if err := s.deleteConnectKey(ctx, r); errors.Is(err, ErrKeyInUse) {
			log.Printf("Service: the connect key of %s is in use at the indexer still and is deleted later", r.Handle)
		} else if err != nil {
			return err
		}
	}
	return s.store.SetRenterStatus(r.ID, stores.RenterClosed)
}

// deleteConnectKey removes the renter's connect key at the indexer and from the record; while
// a deleted account of the key awaits pruning the indexer answers ErrKeyInUse and the key stays.
func (s *Service) deleteConnectKey(ctx context.Context, r stores.Renter) error {
	if err := s.indexd.DeleteConnectKey(ctx, r.ConnectKey); errors.Is(err, ErrKeyInUse) {
		return err
	} else if err != nil && !errors.Is(err, ErrNotFound) {
		return fmt.Errorf("failed to delete the connect key: %w", err)
	}
	return s.store.SetRenterConnectKey(r.ID, "")
}
