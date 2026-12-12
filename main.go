package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/mike76-dev/sombrero/api"
	"github.com/mike76-dev/sombrero/client"
	"github.com/mike76-dev/sombrero/files"
	"github.com/mike76-dev/sombrero/portal"
	"github.com/mike76-dev/sombrero/service"
	"github.com/mike76-dev/sombrero/stores"
	"github.com/mike76-dev/sombrero/web"
	sdk "go.sia.tech/siastorage"
)

const version = "3.4.0-alpha.1"

var storesDir = flag.String("dir", ".", "directory for storing persistent data")
var printVersion = flag.Bool("version", false, "print the version and exit")

// newHTTPHandler wires the API, the file API and the web UI together. The API
// lives under /api, behind the password and the ratelimiter. The file API,
// where there is one, lives under /files with its own ratelimiter and no API
// password: its calls carry an account's session. The web UI is served from
// the root, the administration under /admin: it holds nothing secret, and
// asking for the password itself beats leaving it to the browser's basic
// auth prompt.
func newHTTPHandler(ctx context.Context, a, files, dav, renter, health http.Handler, password string, debug bool) http.Handler {
	inner := a

	// The profiles go behind the password with the rest of the API, and only in the debug mode:
	// left on, they are a way for whoever reaches them to load the server down at will.
	if debug {
		dbg := http.NewServeMux()
		dbg.Handle("/", a)
		dbg.HandleFunc("/debug/pprof/", pprof.Index)
		dbg.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
		dbg.HandleFunc("/debug/pprof/profile", pprof.Profile)
		dbg.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
		dbg.HandleFunc("/debug/pprof/trace", pprof.Trace)
		inner = dbg
	}

	mux := http.NewServeMux()
	mux.Handle("/api/", http.StripPrefix("/api", api.Ratelimit(ctx)(api.Measure("api")(api.BasicAuth(password)(inner)))))
	// The health check needs no password: it says nothing but that the server is up.
	if health != nil {
		mux.Handle("/health", api.Ratelimit(ctx)(health))
	}
	// Said in so many words: the UI asks here whether there is a file API,
	// and a page served in its place would pass for an answer.
	notEnabled := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode("the file API is not enabled")
	}
	if files != nil {
		mux.Handle("/files/", http.StripPrefix("/files", api.Ratelimit(ctx)(api.Measure("files")(files))))
	} else {
		mux.HandleFunc("/files/", notEnabled)
	}
	// WebDAV sees its paths whole, as the handler is told its prefix.
	if dav != nil {
		measured := api.Ratelimit(ctx)(api.Measure("dav")(dav))
		mux.Handle("/dav", measured)
		mux.Handle("/dav/", measured)
	} else {
		mux.HandleFunc("/dav/", notEnabled)
	}
	// The renter area's API, where the server runs the hosted service.
	if renter != nil {
		mux.Handle("/renter/api/", http.StripPrefix("/renter/api", api.Ratelimit(ctx)(api.Measure("renter")(renter))))
	} else {
		mux.HandleFunc("/renter/api/", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode("the hosted service is not enabled")
		})
	}
	mux.Handle("/", api.Measure("web")(web.Handler()))
	return mux
}

// plainDuration prints a duration the way a person would: "15m", not "15m0s".
func plainDuration(d time.Duration) string {
	switch {
	case d >= time.Hour && d%time.Hour == 0:
		return fmt.Sprintf("%dh", d/time.Hour)
	case d >= time.Minute && d%time.Minute == 0:
		return fmt.Sprintf("%dm", d/time.Minute)
	default:
		return d.String()
	}
}

// expiryInterval is how often the versions, the activity and the sharing
// links past their time are dropped.
const expiryInterval = time.Hour

// expire drops the versions older than versionAge, where there is one, on the
// indexd shares through the database and on the renterd shares through the
// server, the activity older than activityAge, where there is one, and the
// expired sharing links, now and then every interval, until the context ends.
func expire(ctx context.Context, db *stores.Database, s *server, versionAge, activityAge time.Duration) {
	ticker := time.NewTicker(expiryInterval)
	defer ticker.Stop()

	for {
		if age := versionAge; age > 0 {
			n, err := db.ExpireVersions(age)
			if err != nil {
				log.Printf("failed to expire versions: %v", err)
			}
			if m, err := s.ExpireRenterdVersions(ctx, age); err != nil {
				log.Printf("failed to expire renterd versions: %v", err)
			} else {
				n += m
			}
			if n > 0 {
				log.Printf("Versioning: dropped %d versions older than %v", n, age)
			}
		}
		if _, err := db.ExpireActivity(activityAge); err != nil {
			log.Printf("failed to expire the activity: %v", err)
		}
		if _, err := db.ExpireLinks(); err != nil {
			log.Printf("failed to expire the links: %v", err)
		}
		if _, err := db.DropUnverifiedRenters(); err != nil {
			log.Printf("failed to drop the unverified renters: %v", err)
		}
		if _, err := db.ExpireRenterTokens(); err != nil {
			log.Printf("failed to expire the renter tokens: %v", err)
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func main() {
	// Parse command-line args.
	flag.Parse()
	if *printVersion {
		fmt.Println(version)
		return
	}

	log.Printf("Starting Sombrero v%s...\n", version)
	dir, err := filepath.Abs(*storesDir)
	if err != nil {
		log.Fatalf("failed to resolve the data directory: %v", err)
	}

	// Read the config file.
	cfg, err := stores.ReadConfig(dir)
	if err != nil {
		log.Fatalf("failed to read the config: %v", err)
	}

	// The API administers the whole server, so it must not be reachable
	// without a password.
	if cfg.API.Password == "" {
		log.Fatal("no API password set: add one to the `api` section of sombrero.yml")
	}

	if cfg.Mode == stores.ModeNormal {
		if len(cfg.Database.Password) < 4 {
			log.Fatal("database password too short")
		}

		if cfg.Indexd.SeedPhrase == "" {
			// Generate a new seed phrase.
			cfg.Indexd.SeedPhrase = sdk.NewSeedPhrase()
			if err := stores.SaveConfig(cfg, dir); err != nil {
				log.Fatalf("failed to generate seed phrase: %v", err)
			}
			// The phrase itself stays out of the log, which outlives the process
			// and is readable by more than whoever may read the config file.
			log.Printf("Generated a new seed phrase and saved it to %s; back it up, as the data on indexd shares cannot be recovered without it", filepath.Join(dir, "sombrero.yml"))
		}

		if cfg.Backup.Enabled {
			if local := cfg.Backup.Local(); local > 0 {
				log.Printf("Backups: a catalog is written to %s every %s, keeping %d", cfg.Backup.Path, plainDuration(local), cfg.Backup.KeepCount())
			}
			if network := cfg.NetworkBackup(); network > 0 {
				keep := cfg.Backup.KeepCount()
				log.Printf("Backups: a catalog is written into each share every %s, keeping %d", plainDuration(network), keep)
				// A catalog is pruned after keep intervals, and leaves the
				// database only with the leftover data, after the buffer age.
				if age := cfg.BufferAge(true); network*time.Duration(keep) < age {
					log.Printf("Backups: WARNING: with networkInterval %s and keep %d, a catalog is removed after %s, before the leftover data is uploaded after %s, so no catalog ever reaches the network; set networkInterval to at least %s", plainDuration(network), keep, plainDuration(network*time.Duration(keep)), plainDuration(age), plainDuration(age))
				}
			}
			if cfg.Indexd.MaxBufferAge == 0 {
				log.Printf("Backups: maxBufferAge is unset, so the leftover data of a backed-up share is uploaded after %s to be covered by them", plainDuration(cfg.BufferAge(true)))
			}
		}
	} else {
		log.Println("Running in Lite mode: only renterd shares are supported")
	}

	// Start a thread to watch for the stop signal.
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	watchStackDumps()

	// Open the store: a SQL database in the Normal mode,
	// a JSON file in the Lite mode.
	var db stores.Store
	if cfg.Mode == stores.ModeLite {
		db, err = stores.NewJSONStore(dir)
	} else {
		db, err = stores.NewStore(ctx, cfg.Database)
	}
	if err != nil {
		log.Fatalf("failed to open the store: %v", err)
	}
	defer db.Close()

	// The config refuses versioning in the Lite mode, so the store is the database here.
	var versionAge time.Duration
	if pg, ok := db.(*stores.Database); ok && cfg.Versioning.Enabled {
		gap, session, count, age := cfg.Versioning.Retention()
		pg.SetVersioning(stores.VersionPolicy{Keep: true, Gap: gap, MaxSession: session, Count: count})
		log.Printf("Versioning: keeping up to %d versions per file for %v, one per editing session (gap %v, at most %v)", count, age, gap, session)
		versionAge = age
	}

	// Start listening on the SMB port 445.
	l, err := net.Listen("tcp", ":445")
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("SMB: listening at %s ...\n", l.Addr())
	defer l.Close()

	// The identity that anonymous sessions act as has to exist before one can
	// be established, and nothing else creates it.
	if cfg.Anonymous {
		if _, err := db.EnsureAnonymous(); err != nil {
			log.Fatalf("failed to prepare anonymous access: %v", err)
		}
	}

	// Start the SMB server.
	server := newServer(ctx, l, db, cfg)
	server.applyCapabilities()
	db.WithShares(server)
	if pg, ok := db.(*stores.Database); ok {
		go expire(ctx, pg, server, versionAge, cfg.Activity.Retention.Interval(stores.DefaultActivityRetention))
	}

	// Start the API server.
	lAPI, err := net.Listen("tcp", cfg.API.Address)
	if err != nil {
		log.Fatal(err)
	}
	defer lAPI.Close()
	a := api.NewAPI(ctx, db, server, cfg, version)
	var renterArea http.Handler
	// The config refuses the service in the Lite mode, so the store is the database here.
	if pg, ok := db.(*stores.Database); ok && cfg.Service.Enabled {
		meta := api.AppMetadata(cfg.Indexd)
		admin := service.NewIndexd(cfg.Service.IndexdAdmin.Address, cfg.Service.IndexdAdmin.Password)
		connector := &service.SDKConnector{Meta: meta, Seed: cfg.Indexd.SeedPhrase}
		svc := service.New(pg, admin, connector, server, cfg.Service, meta.AppID)
		a.SetService(svc)
		renterArea = portal.New(svc, cfg.Service)
		go svc.Run(ctx)
		log.Printf("Service: renters are connected to the share %q and billed in %s", cfg.Service.Share, cfg.Service.Billing.Currency)
		if cfg.Service.Wallet.Enabled() {
			go svc.Watch(ctx)
			log.Printf("Service: Siacoin payments are received through walletd at %s", cfg.Service.Wallet.Address)
		}
		if cfg.Service.Stripe.Enabled() {
			log.Printf("Service: online payments go through Stripe; the webhook endpoint is %s/renter/api/stripe/webhook", strings.TrimSuffix(cfg.Service.PublicURL, "/"))
		}
		switch {
		case cfg.Service.Mail.Host == "":
			log.Println("Service: no mail server is configured, so the mails go to the log")
		case cfg.Service.Signup:
			log.Printf("Service: the signup is open at %s/renter/signup", strings.TrimSuffix(cfg.Service.PublicURL, "/"))
		}
	}
	var fileAPI, dav http.Handler
	if cfg.Files.Enabled {
		fh := files.New(db, server)
		if err := fh.SetThumbnailDir(filepath.Join(dir, "thumbnails")); err != nil {
			log.Fatal(err)
		}
		if cfg.Editor.Collabora != "" {
			if err := fh.SetEditor(cfg.Editor.Collabora, cfg.Editor.URL); err != nil {
				log.Fatal(err)
			}
		}
		fileAPI, dav = fh, fh.DAV()
	} else if cfg.Editor.Collabora != "" {
		log.Println("The editor is configured, but the file API it works through is not enabled")
	}
	apiSrv := &http.Server{Handler: newHTTPHandler(ctx, a, fileAPI, dav, renterArea, a.Health(), cfg.API.Password, cfg.Debug)}
	go apiSrv.Serve(lAPI)
	log.Printf("API and web UI: listening at http://%s, administration at http://%s/admin ...\n", lAPI.Addr(), lAPI.Addr())
	if cfg.Files.Enabled {
		log.Printf("File API: serving at http://%s/files, WebDAV at http://%s/dav ...\n", lAPI.Addr(), lAPI.Addr())
		if cfg.Editor.Collabora != "" {
			log.Printf("Editor: documents are edited with %s ...\n", cfg.Editor.Collabora)
		}
	}

	go func() {
		func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-time.After(10 * time.Minute):
					server.mu.Lock()
					cl := make([]*connection, 0, len(server.connectionList))
					for _, cn := range server.connectionList {
						cl = append(cl, cn)
					}
					server.mu.Unlock()

					// Drop unused connections.
					for _, cn := range cl {
						if cn.isStale() {
							// A connection this server drops itself and one whose client
							// went away end the same way, so the reason is only on record
							// if it is put there here.
							if server.debug {
								log.Printf("Dropping connection from %s: nothing has come over it for %v", cn.clientName, staleThreshold)
							}

							server.closeConnection(cn)
						}
					}
				}
			}
		}()

		log.Println("Received interrupt signal, shutting down...")
		server.mu.Lock()
		server.enabled = false
		conns := make([]*connection, 0, len(server.connectionList))
		shares := make([]*share, 0, len(server.shareList))
		for _, c := range server.connectionList {
			conns = append(conns, c)
		}
		for _, s := range server.shareList {
			shares = append(shares, s)
		}
		server.mu.Unlock()

		// Refused from now on rather than accepted and dropped, which clients answer by reconnecting.
		l.Close()

		for _, connection := range conns {
			log.Printf("Closing connection from client %s\n", connection.clientName)
			connection.conn.Close()
			connection.once.Do(func() { close(connection.closeChan) })
		}

		// Each client drains what it has in flight before giving up on it, so
		// they are closed side by side rather than one shutdown timeout after
		// another.
		var wg sync.WaitGroup
		closeClient := func(c client.Client) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := c.Close(); err != nil {
					log.Printf("failed to close client: %v", err)
				}
			}()
		}
		for _, share := range shares {
			for _, c := range share.clients() {
				closeClient(c)
			}
		}
		wg.Wait()

		apiSrv.Close()
		lAPI.Close()

		// Only now, with nothing left that needs the store: the clients spend
		// their shutdown recording, requeueing and unpinning what they were in
		// the middle of, and closing the store cuts all of that off.
		db.Close()

		os.Exit(0)
	}()

	server.acceptConnections(l)

	// The listener is closed by the shutdown, which exits the process once it is done.
	select {}
}
