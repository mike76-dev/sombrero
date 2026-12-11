package stores

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.sia.tech/coreutils/wallet"
	"gopkg.in/yaml.v3"
)

// TestBufferAgeYAML verifies how the buffer age is read from and written to the
// config file, in particular that leaving it out means never.
func TestBufferAgeYAML(t *testing.T) {
	tests := []struct {
		yaml string
		want BufferAge
		fail bool
	}{
		{yaml: "maxBufferAge: 24h", want: BufferAge(24 * time.Hour)},
		{yaml: "maxBufferAge: 30m", want: BufferAge(30 * time.Minute)},
		{yaml: "maxBufferAge: never", want: 0},
		{yaml: "maxBufferAge: Never", want: 0},
		{yaml: "maxBufferAge: ''", want: 0},
		{yaml: "maxBufferAge: '  24h  '", want: BufferAge(24 * time.Hour)},
		{yaml: "maxBufferAge: '  never  '", want: 0},
		{yaml: "appName: Sombrero", want: 0},
		{yaml: "maxBufferAge: 0", want: 0},
		{yaml: "maxBufferAge: 0s", want: 0},
		{yaml: "maxBufferAge: 86400", fail: true},
		{yaml: "maxBufferAge: -1h", fail: true},
		{yaml: "maxBufferAge: soon", fail: true},
	}

	for _, tc := range tests {
		var cfg IndexdConfig
		err := yaml.Unmarshal([]byte(tc.yaml), &cfg)

		if tc.fail {
			if err == nil {
				t.Fatalf("%q: want an error, got %v", tc.yaml, cfg.MaxBufferAge)
			}
			continue
		}

		if err != nil {
			t.Fatalf("%q: %v", tc.yaml, err)
		}
		if cfg.MaxBufferAge != tc.want {
			t.Fatalf("%q: want %v, got %v", tc.yaml, tc.want, cfg.MaxBufferAge)
		}
	}
}

// TestCheckIntervalYAML verifies how the interval of a periodic check is read
// from the config file, in particular that leaving it out means the default
// while turning the check off has to be said out loud.
func TestCheckIntervalYAML(t *testing.T) {
	tests := []struct {
		yaml string
		want CheckInterval
		fail bool
	}{
		{yaml: "fragmentationCheck: 6h", want: CheckInterval(6 * time.Hour)},
		{yaml: "fragmentationCheck: 30m", want: CheckInterval(30 * time.Minute)},
		{yaml: "fragmentationCheck: never", want: -1},
		{yaml: "fragmentationCheck: Never", want: -1},
		{yaml: "fragmentationCheck: off", want: -1},
		{yaml: "fragmentationCheck: default", want: 0},
		{yaml: "fragmentationCheck: ''", want: 0},
		{yaml: "fragmentationCheck: '  6h  '", want: CheckInterval(6 * time.Hour)},
		{yaml: "appName: Sombrero", want: 0},
		{yaml: "fragmentationCheck: 0", fail: true},
		{yaml: "fragmentationCheck: 0s", fail: true},
		{yaml: "fragmentationCheck: 3600", fail: true},
		{yaml: "fragmentationCheck: -1h", fail: true},
		{yaml: "fragmentationCheck: sometimes", fail: true},
	}

	for _, tc := range tests {
		var cfg IndexdConfig
		err := yaml.Unmarshal([]byte(tc.yaml), &cfg)

		if tc.fail {
			if err == nil {
				t.Fatalf("%q: want an error, got %v", tc.yaml, cfg.FragmentationCheck)
			}
			continue
		}

		if err != nil {
			t.Fatalf("%q: %v", tc.yaml, err)
		}
		if cfg.FragmentationCheck != tc.want {
			t.Fatalf("%q: want %v, got %v", tc.yaml, tc.want, cfg.FragmentationCheck)
		}
	}
}

// TestFragmentationDefaults verifies that the monitor's settings fall back to
// the defaults when the config leaves them out, and that turning the check off
// is reported as an interval of zero.
func TestFragmentationDefaults(t *testing.T) {
	tests := []struct {
		cfg            IndexdConfig
		wantThreshold  float64
		wantInterval   time.Duration
		wantDefragment bool
	}{
		{
			cfg:           IndexdConfig{},
			wantThreshold: DefaultFragmentationThreshold,
			wantInterval:  DefaultFragmentationCheck,
		},
		{
			cfg:           IndexdConfig{FragmentationThreshold: 0.5, FragmentationCheck: CheckInterval(6 * time.Hour)},
			wantThreshold: 0.5,
			wantInterval:  6 * time.Hour,
		},
		{
			// Off leaves the threshold alone: it still applies to the
			// listing the API serves on demand.
			cfg:           IndexdConfig{FragmentationThreshold: 0.5, FragmentationCheck: -1},
			wantThreshold: 0.5,
			wantInterval:  0,
		},
		{
			// Repacking is opt-in, and does not come with a default of
			// its own: it runs at whatever the check is set to.
			cfg:            IndexdConfig{Defragment: true},
			wantThreshold:  DefaultFragmentationThreshold,
			wantInterval:   DefaultFragmentationCheck,
			wantDefragment: true,
		},
	}

	for _, tc := range tests {
		threshold, interval, defragment := tc.cfg.Fragmentation()
		if threshold != tc.wantThreshold || interval != tc.wantInterval || defragment != tc.wantDefragment {
			t.Fatalf("%+v: want %v every %v (defragment %v), got %v every %v (defragment %v)",
				tc.cfg, tc.wantThreshold, tc.wantInterval, tc.wantDefragment, threshold, interval, defragment)
		}
	}
}

// TestReadConfigRejectsBadThreshold verifies that a threshold that would report
// either every slab or none of them is refused rather than quietly applied.
func TestReadConfigRejectsBadThreshold(t *testing.T) {
	dir := t.TempDir()
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "sombrero.yml"), []byte(body), 0600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}

	for _, body := range []string{"indexd:\n  fragmentationThreshold: -0.1\n", "indexd:\n  fragmentationThreshold: 1.5\n"} {
		write(body)
		if _, err := ReadConfig(dir); err == nil {
			t.Fatalf("ReadConfig(%q): want an error, got none", body)
		}
	}

	write("indexd:\n  fragmentationThreshold: 0.25\n")
	if _, err := ReadConfig(dir); err != nil {
		t.Fatalf("ReadConfig: %v", err)
	}
}

// TestBackupConfig verifies how the backup section is read: what it defaults to,
// what turns each tier off, what it does to the buffer age, and what it refuses.
func TestBackupConfig(t *testing.T) {
	dir := t.TempDir()
	read := func(body string) (Config, error) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "sombrero.yml"), []byte(body), 0600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		return ReadConfig(dir)
	}

	// Off unless asked for, and then on with its defaults.
	cfg, err := read("api:\n  password: x\n")
	if err != nil {
		t.Fatalf("ReadConfig: %v", err)
	}
	if cfg.Backup.Enabled || cfg.Backup.Local() != 0 || cfg.NetworkBackup() != 0 || cfg.BufferAge(true) != 0 {
		t.Errorf("backups are on without being asked for: %+v", cfg.Backup)
	}

	cfg, err = read("backup:\n  enabled: true\n")
	if err != nil {
		t.Fatalf("ReadConfig: %v", err)
	}
	b := cfg.Backup
	if b.Local() != 0 || cfg.NetworkBackup() != DefaultBackupBufferAge || b.KeepCount() != DefaultBackupKeep || b.Inline() != DefaultBackupInlineCap {
		t.Errorf("the defaults: got local %s, network %s, keep %d, inline %d", b.Local(), cfg.NetworkBackup(), b.KeepCount(), b.Inline())
	}
	if cfg.BufferAge(true) != DefaultBackupBufferAge {
		t.Errorf("the buffer age with backups on and none set: got %s", cfg.BufferAge(true))
	}
	if cfg.BufferAge(false) != 0 {
		t.Errorf("the buffer age of a share left out of the backups: got %s", cfg.BufferAge(false))
	}

	// The catalogs follow a buffer age that is set, unless told otherwise.
	cfg, err = read("backup:\n  enabled: true\nindexd:\n  maxBufferAge: 1h\n")
	if err != nil {
		t.Fatalf("ReadConfig: %v", err)
	}
	if cfg.NetworkBackup() != time.Hour {
		t.Errorf("the network interval with a buffer age of 1h: got %s", cfg.NetworkBackup())
	}
	cfg, err = read("backup:\n  enabled: true\n  networkInterval: 2h\nindexd:\n  maxBufferAge: 1h\n")
	if err != nil {
		t.Fatalf("ReadConfig: %v", err)
	}
	if cfg.NetworkBackup() != 2*time.Hour {
		t.Errorf("the network interval that was set: got %s", cfg.NetworkBackup())
	}

	// Everything set says what it says, and a set buffer age is left alone.
	cfg, err = read("backup:\n  enabled: true\n  path: /tmp/x\n  interval: 5m\n  networkInterval: never\n  keep: 3\n  inlineCap: 1024\nindexd:\n  maxBufferAge: 1h\n")
	if err != nil {
		t.Fatalf("ReadConfig: %v", err)
	}
	b = cfg.Backup
	if b.Local() != 5*time.Minute || cfg.NetworkBackup() != 0 || b.KeepCount() != 3 || b.Inline() != 1024 {
		t.Errorf("the settings: got local %s, network %s, keep %d, inline %d", b.Local(), cfg.NetworkBackup(), b.KeepCount(), b.Inline())
	}
	if cfg.BufferAge(true) != time.Hour || cfg.BufferAge(false) != time.Hour {
		t.Errorf("the buffer age that was set: got %s and %s", cfg.BufferAge(true), cfg.BufferAge(false))
	}

	for _, body := range []string{
		"backup:\n  enabled: true\n  networkInterval: never\n", // nothing to write anywhere
		"mode: lite\nbackup:\n  enabled: true\n",               // nothing to back up
		"backup:\n  enabled: true\n  keep: -1\n",
	} {
		if _, err := read(body); err == nil {
			t.Errorf("ReadConfig(%q): want an error, got none", body)
		}
	}

	// The section survives being written out and read back, and the defaults
	// stay out of the file.
	want := Config{API: APIConfig{Address: defaultAPIAddress}, Backup: BackupConfig{Enabled: true, Path: "/tmp/x", Keep: 3}}
	if err := SaveConfig(want, dir); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	got, err := ReadConfig(dir)
	if err != nil {
		t.Fatalf("ReadConfig: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("want %+v, got %+v", want, got)
	}
	out, err := yaml.Marshal(Config{})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if strings.Contains(string(out), "backup") {
		t.Errorf("want the backup section left out of a default config, got %q", out)
	}
}

// TestIndexdConfigRoundTrip verifies that the packing settings survive being
// written out and read back, and that the defaults stay out of the file.
func TestIndexdConfigRoundTrip(t *testing.T) {
	cfg := IndexdConfig{
		Name:                   "Sombrero",
		MaxBufferAge:           BufferAge(24 * time.Hour),
		FragmentationThreshold: 0.4,
		FragmentationCheck:     CheckInterval(6 * time.Hour),
	}

	out, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	var got IndexdConfig
	if err := yaml.Unmarshal(out, &got); err != nil {
		t.Fatalf("Unmarshal(%q): %v", out, err)
	}
	if !reflect.DeepEqual(got, cfg) {
		t.Fatalf("want %+v, got %+v", cfg, got)
	}

	// Left at their defaults, neither setting clutters the config file.
	out, err = yaml.Marshal(IndexdConfig{Name: "Sombrero"})
	if err != nil {
		t.Fatalf("Marshal defaults: %v", err)
	}
	for _, key := range []string{"maxBufferAge", "fragmentationThreshold", "fragmentationCheck"} {
		if strings.Contains(string(out), key) {
			t.Fatalf("want %q left out of a default config, got %q", key, out)
		}
	}
}

// TestReadConfigRejectsUnknownFields verifies that a mistyped setting is
// reported instead of being silently ignored, which is what keeps a typo in the
// packing settings from leaving them at their defaults unnoticed.
// TestAnonymousDefaultsOff verifies that a config that says nothing about
// anonymous access does not allow it, and that the setting is left out of what
// is written back rather than saved as a false the reader cannot tell from an
// omission.
func TestAnonymousDefaultsOff(t *testing.T) {
	dir := t.TempDir()

	if err := os.WriteFile(filepath.Join(dir, "sombrero.yml"), []byte("mode: lite\n"), 0600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	cfg, err := ReadConfig(dir)
	if err != nil {
		t.Fatalf("ReadConfig: %v", err)
	}
	if cfg.Anonymous {
		t.Fatal("want anonymous access off when the config leaves it out")
	}

	if err := SaveConfig(cfg, dir); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	saved, err := os.ReadFile(filepath.Join(dir, "sombrero.yml"))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if strings.Contains(string(saved), "anonymous") {
		t.Fatalf("want the setting left out, got:\n%s", saved)
	}

	// And it is read back when it is there.
	if err := os.WriteFile(filepath.Join(dir, "sombrero.yml"), []byte("anonymous: true\n"), 0600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if cfg, err := ReadConfig(dir); err != nil || !cfg.Anonymous {
		t.Fatalf("ReadConfig: want anonymous access on, got %v (%v)", cfg.Anonymous, err)
	}
}

func TestReadConfigRejectsUnknownFields(t *testing.T) {
	dir := t.TempDir()
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "sombrero.yml"), []byte(body), 0600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}

	write("indexd:\n  maxBufferAge: 24h\n")
	if _, err := ReadConfig(dir); err != nil {
		t.Fatalf("ReadConfig: %v", err)
	}

	write("indexd:\n  maxBufferAg: 24h\n")
	if _, err := ReadConfig(dir); err == nil {
		t.Fatal("ReadConfig with a mistyped setting: want an error, got none")
	}

	if _, err := ReadConfig(t.TempDir()); err == nil {
		t.Fatal("ReadConfig without a config file: want an error, got none")
	}
}

// TestReadConfigFilesSection verifies that the file API is off unless the
// config turns it on, and that the Lite mode cannot.
func TestReadConfigFilesSection(t *testing.T) {
	dir := t.TempDir()
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "sombrero.yml"), []byte(body), 0600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}

	write("api:\n  password: hunter2\n")
	cfg, err := ReadConfig(dir)
	if err != nil {
		t.Fatalf("ReadConfig: %v", err)
	}
	if cfg.Files.Enabled {
		t.Fatal("want the file API off by default, got it on")
	}

	write("mode: normal\napi:\n  password: hunter2\nfiles:\n  enabled: true\n")
	cfg, err = ReadConfig(dir)
	if err != nil {
		t.Fatalf("ReadConfig: %v", err)
	}
	if !cfg.Files.Enabled {
		t.Fatal("want the file API on, got it off")
	}

	write("mode: lite\napi:\n  password: hunter2\nfiles:\n  enabled: true\n")
	if _, err := ReadConfig(dir); err == nil {
		t.Fatal("ReadConfig with the file API in the Lite mode: want an error, got none")
	}
}

// TestReadConfigVersioningSection verifies that versioning is off by default,
// comes with its defaults filled in, and takes its own rules.
func TestReadConfigVersioningSection(t *testing.T) {
	dir := t.TempDir()
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "sombrero.yml"), []byte(body), 0600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}

	write("api:\n  password: hunter2\n")
	cfg, err := ReadConfig(dir)
	if err != nil {
		t.Fatalf("ReadConfig: %v", err)
	}
	if cfg.Versioning.Enabled {
		t.Fatal("want versioning off by default, got it on")
	}
	gap, session, count, age := cfg.Versioning.Retention()
	if gap != DefaultVersionGap || session != DefaultVersionSession || count != DefaultVersionCount || age != DefaultVersionAge {
		t.Errorf("want the defaults, got %v, %v, %d, %v", gap, session, count, age)
	}

	write("api:\n  password: hunter2\nversioning:\n  enabled: true\n  gap: never\n  maxSession: 2h\n  maxVersions: 3\n  maxAge: 48h\n")
	cfg, err = ReadConfig(dir)
	if err != nil {
		t.Fatalf("ReadConfig: %v", err)
	}
	gap, session, count, age = cfg.Versioning.Retention()
	if !cfg.Versioning.Enabled || gap != 0 || session != 2*time.Hour || count != 3 || age != 48*time.Hour {
		t.Errorf("want versioning on keeping every save, 2h sessions, 3 versions and 48h, got %v, %v, %v, %d, %v", cfg.Versioning.Enabled, gap, session, count, age)
	}

	write("api:\n  password: hunter2\nversioning:\n  enabled: true\n  maxSession: never\n  maxAge: never\n")
	cfg, err = ReadConfig(dir)
	if err != nil {
		t.Fatalf("ReadConfig: %v", err)
	}
	if _, session, _, age := cfg.Versioning.Retention(); session != 0 || age != 0 {
		t.Errorf("want sessions uncapped and versions kept for good, got %v and %v", session, age)
	}
	if got := cfg.Activity.Retention.Interval(DefaultActivityRetention); got != DefaultActivityRetention {
		t.Errorf("want the activity kept for the default, got %v", got)
	}

	write("api:\n  password: hunter2\nactivity:\n  retention: 24h\n")
	cfg, err = ReadConfig(dir)
	if err != nil {
		t.Fatalf("ReadConfig: %v", err)
	}
	if got := cfg.Activity.Retention.Interval(DefaultActivityRetention); got != 24*time.Hour {
		t.Errorf("want the activity kept for a day, got %v", got)
	}
	write("api:\n  password: hunter2\nactivity:\n  retention: never\n")
	cfg, err = ReadConfig(dir)
	if err != nil {
		t.Fatalf("ReadConfig: %v", err)
	}
	if got := cfg.Activity.Retention.Interval(DefaultActivityRetention); got != 0 {
		t.Errorf("want the activity kept for good, got %v", got)
	}

	for name, body := range map[string]string{
		"the Lite mode":     "mode: lite\napi:\n  password: hunter2\nversioning:\n  enabled: true\n",
		"a negative count":  "api:\n  password: hunter2\nversioning:\n  enabled: true\n  maxVersions: -1\n",
		"a zero gap":        "api:\n  password: hunter2\nversioning:\n  enabled: true\n  gap: 0s\n",
		"an unknown period": "api:\n  password: hunter2\nversioning:\n  enabled: true\n  maxAge: 30d\n",
	} {
		write(body)
		if _, err := ReadConfig(dir); err == nil {
			t.Errorf("ReadConfig with %s: want an error, got none", name)
		}
	}
}

// TestReadConfigServiceSection verifies that the service section is read, is
// off by default, and needs the Normal mode, a share, a currency and indexd.
func TestReadConfigServiceSection(t *testing.T) {
	dir := t.TempDir()
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "sombrero.yml"), []byte(body), 0600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}

	write("api:\n  password: hunter2\n")
	cfg, err := ReadConfig(dir)
	if err != nil || cfg.Service.Enabled {
		t.Fatalf("want the service off by default, got %+v, %v", cfg.Service, err)
	}

	const indexd = "  indexdAdmin:\n    address: http://127.0.0.1:9970\n    password: secret\n"
	const tax = "    tax:\n      home: DE\n      rates:\n        DE: 19\n      otherRate: 0\n      otherNote: Outside the area.\n      businessArea: [AT, FR]\n      businessNote: Reverse charge.\n"
	const service = "service:\n  enabled: true\n  share: shared\n" + indexd + "  billing:\n    currency: EUR\n    grace: 72h\n" + tax
	seed := wallet.NewSeedPhrase()
	write("api:\n  password: hunter2\n" + service + "  wallet:\n    address: http://127.0.0.1:9984\n    walletID: \"1\"\n    seed: " + seed + "\n")
	cfg, err = ReadConfig(dir)
	if err != nil {
		t.Fatalf("ReadConfig: %v", err)
	}
	b := cfg.Service.Billing
	if !cfg.Service.Enabled || cfg.Service.Share != "shared" || b.Currency != "EUR" || cfg.Service.IndexdAdmin.Address != "http://127.0.0.1:9970" || cfg.Service.IndexdAdmin.Password != "secret" {
		t.Errorf("want the section read, got %+v", cfg.Service)
	}
	if w := cfg.Service.Wallet; !w.Enabled() || w.WalletID != "1" || w.Seed != seed || w.ToleranceOrDefault() != DefaultTolerance {
		t.Errorf("want the wallet read with its defaults, got %+v", w)
	}
	if unlock, final := cfg.Service.Wallet.Confirmations(); unlock != DefaultUnlockConfirmations || final != DefaultFinalConfirmations {
		t.Errorf("want the default confirmations, got %d and %d", unlock, final)
	}
	if b.Grace.Or(DefaultGrace) != 72*time.Hour || b.LeadTime.Or(DefaultLeadTime) != DefaultLeadTime || b.Tax.Rates["DE"] != 19 || len(b.Tax.BusinessArea) != 2 || b.Tax.OtherRate == nil || *b.Tax.OtherRate != 0 || b.Tax.OtherNote == "" {
		t.Errorf("want the periods and the tax rule read with defaults for the rest, got %+v", b)
	}

	exempt := "service:\n  enabled: true\n  share: shared\n" + indexd + "  billing:\n    currency: EUR\n    tax:\n      exempt: true\n      exemptNote: No tax is charged.\n"
	write("api:\n  password: hunter2\n" + exempt)
	if cfg, err := ReadConfig(dir); err != nil || !cfg.Service.Billing.Tax.Exempt {
		t.Errorf("an exempt rule needs no rates, got %+v, %v", cfg.Service.Billing.Tax, err)
	}

	const mail = "  mail:\n    host: smtp.example.net\n    port: 465\n    user: service@example.net\n    password: secret\n    from: service@example.net\n"
	write("api:\n  password: hunter2\nservice:\n  enabled: true\n  signup: true\n  publicURL: https://storage.example\n  share: shared\n" + indexd + mail + "  billing:\n    currency: EUR\n" + tax)
	if cfg, err := ReadConfig(dir); err != nil || !cfg.Service.Signup || cfg.Service.Mail.Host != "smtp.example.net" || cfg.Service.Mail.Port != 465 || cfg.Service.Mail.From != "service@example.net" {
		t.Errorf("want the signup and the mail settings read, got %+v, %v", cfg.Service, err)
	}

	if err := os.WriteFile(filepath.Join(dir, "terms.html"), []byte("<p>Terms</p>"), 0600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	write("api:\n  password: hunter2\n" + service + "  terms: terms.html\n")
	if cfg, err := ReadConfig(dir); err != nil || cfg.Service.Terms != filepath.Join(dir, "terms.html") {
		t.Errorf("want the terms file resolved against the directory, got %q, %v", cfg.Service.Terms, err)
	}

	for name, body := range map[string]string{
		"a missing terms file":        "api:\n  password: hunter2\n" + service + "  terms: missing.html\n",
		"the Lite mode":               "mode: lite\napi:\n  password: hunter2\n" + service,
		"no share":                    "api:\n  password: hunter2\nservice:\n  enabled: true\n" + indexd + "  billing:\n    currency: EUR\n" + tax,
		"no currency":                 "api:\n  password: hunter2\nservice:\n  enabled: true\n  share: shared\n" + indexd + "  billing:\n" + tax,
		"a bad currency":              "api:\n  password: hunter2\nservice:\n  enabled: true\n  share: shared\n" + indexd + "  billing:\n    currency: euro\n" + tax,
		"no indexd":                   "api:\n  password: hunter2\nservice:\n  enabled: true\n  share: shared\n  billing:\n    currency: EUR\n" + tax,
		"no home rate":                "api:\n  password: hunter2\nservice:\n  enabled: true\n  share: shared\n" + indexd + "  billing:\n    currency: EUR\n    tax:\n      home: DE\n      rates:\n        AT: 20\n",
		"a bad other rate":            "api:\n  password: hunter2\nservice:\n  enabled: true\n  share: shared\n" + indexd + "  billing:\n    currency: EUR\n    tax:\n      home: DE\n      rates:\n        DE: 19\n      otherRate: 100\n",
		"a wallet without an ID":      "api:\n  password: hunter2\nservice:\n  enabled: true\n  share: shared\n" + indexd + "  billing:\n    currency: EUR\n" + tax + "  wallet:\n    address: http://127.0.0.1:9984\n    seed: " + seed + "\n",
		"a wallet with a bad seed":    "api:\n  password: hunter2\nservice:\n  enabled: true\n  share: shared\n" + indexd + "  billing:\n    currency: EUR\n" + tax + "  wallet:\n    address: http://127.0.0.1:9984\n    walletID: \"1\"\n    seed: not a phrase\n",
		"a bad wallet tolerance":      "api:\n  password: hunter2\nservice:\n  enabled: true\n  share: shared\n" + indexd + "  billing:\n    currency: EUR\n" + tax + "  wallet:\n    address: http://127.0.0.1:9984\n    walletID: \"1\"\n    seed: " + seed + "\n    tolerance: 100\n",
		"stripe without a webhook":    "api:\n  password: hunter2\nservice:\n  enabled: true\n  share: shared\n  publicURL: https://storage.example\n" + indexd + "  billing:\n    currency: EUR\n" + tax + "  stripe:\n    secretKey: rk_test_1\n",
		"stripe without a public URL": "api:\n  password: hunter2\nservice:\n  enabled: true\n  share: shared\n" + indexd + "  billing:\n    currency: EUR\n" + tax + "  stripe:\n    secretKey: rk_test_1\n    webhookSecret: whsec_1\n",
		"no tax rule":                 "api:\n  password: hunter2\nservice:\n  enabled: true\n  share: shared\n" + indexd + "  billing:\n    currency: EUR\n",
		"a bad period":                "api:\n  password: hunter2\nservice:\n  enabled: true\n  share: shared\n" + indexd + "  billing:\n    currency: EUR\n    grace: soon\n" + tax,
		"signup without a public URL": "api:\n  password: hunter2\nservice:\n  enabled: true\n  signup: true\n  share: shared\n" + indexd + "  billing:\n    currency: EUR\n" + tax,
		"mail without a from address": "api:\n  password: hunter2\nservice:\n  enabled: true\n  share: shared\n" + indexd + "  mail:\n    host: smtp.example.net\n  billing:\n    currency: EUR\n" + tax,
	} {
		write(body)
		if _, err := ReadConfig(dir); err == nil {
			t.Errorf("ReadConfig with %s: want an error, got none", name)
		}
	}
}

// TestReadConfigDefaultsAPIAddress verifies that a config that says nothing
// about the API address gets localhost rather than every interface, since
// net.Listen treats an empty address as a wildcard bind on a random port.
func TestReadConfigDefaultsAPIAddress(t *testing.T) {
	dir := t.TempDir()
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "sombrero.yml"), []byte(body), 0600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}

	write("api:\n  password: hunter2\n")
	cfg, err := ReadConfig(dir)
	if err != nil {
		t.Fatalf("ReadConfig: %v", err)
	}
	if cfg.API.Address != defaultAPIAddress {
		t.Fatalf("want the API address defaulted to %q, got %q", defaultAPIAddress, cfg.API.Address)
	}

	// An address that is spelled out is left alone.
	write("api:\n  address: 0.0.0.0:8080\n  password: hunter2\n")
	cfg, err = ReadConfig(dir)
	if err != nil {
		t.Fatalf("ReadConfig: %v", err)
	}
	if cfg.API.Address != "0.0.0.0:8080" {
		t.Fatalf("want the configured API address kept, got %q", cfg.API.Address)
	}
}

// TestSaveConfigRoundTrip verifies that a saved config reads back as it was,
// since the server rewrites the file after generating a seed phrase.
func TestSaveConfigRoundTrip(t *testing.T) {
	dir := t.TempDir()

	cfg := Config{
		Debug:          true,
		Mode:           ModeLite,
		MaxConnections: 30,
		Anonymous:      true,
		API:            APIConfig{Address: "127.0.0.1:9999", Password: "hunter2"},
		Database:       DatabaseConfig{Host: "127.0.0.1", Port: 5432, User: "postgres", Database: "sombrero", SSLMode: "disable"},
		Indexd: IndexdConfig{
			Name:                   "Sombrero",
			SeedPhrase:             "seed",
			MaxBufferAge:           BufferAge(24 * time.Hour),
			FragmentationThreshold: 0.4,
			FragmentationCheck:     CheckInterval(6 * time.Hour),
		},
	}

	if err := SaveConfig(cfg, dir); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	got, err := ReadConfig(dir)
	if err != nil {
		t.Fatalf("ReadConfig: %v", err)
	}
	if !reflect.DeepEqual(got, cfg) {
		t.Fatalf("want %+v, got %+v", cfg, got)
	}
}
