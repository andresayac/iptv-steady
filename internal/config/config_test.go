package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const minimal = `
server: {listen: ":1"}
accounts:
  - {name: one, url: "${URL_VALUE}", username: "${USER_VALUE}", password: secret}
`

func writeFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestMissingEnvironmentVariableIsNamed(t *testing.T) {
	_, err := Load(writeFile(t, "config.yaml", minimal))
	if err == nil || !strings.Contains(err.Error(), "URL_VALUE") {
		t.Fatalf("error = %v", err)
	}
}

func TestUnknownFieldsAreRejected(t *testing.T) {
	_, err := Load(writeFile(t, "config.yaml", "servr: {listen: x}"))
	if err == nil || !strings.Contains(err.Error(), "servr") {
		t.Fatalf("error = %v", err)
	}
}

func TestIncompleteConfigurationListsWhatIsMissing(t *testing.T) {
	t.Setenv("URL_VALUE", "https://provider.example/")
	t.Setenv("USER_VALUE", "user")
	_, err := Load(writeFile(t, "config.yaml", minimal))
	for _, want := range []string{"file.stall_timeout must be positive", "at least one user is required", "data_dir is required"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("error should mention %q: %v", want, err)
		}
	}
}

func TestUnknownCategorySectionIsRejected(t *testing.T) {
	cfg := &Config{Catalog: Catalog{Categories: Categories{Sections: map[string]CategorySection{"movies": {}}}}}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), `unknown section "movies"`) {
		t.Fatalf("error = %v", err)
	}
}

func TestReserveMarksMustBeOrdered(t *testing.T) {
	cfg := &Config{File: File{Reserve: Reserve{Empty: 30, Low: 3, Full: 60, MinSupply: 1.5}}}
	err := cfg.Validate()
	for _, want := range []string{"file.reserve needs empty < low < full", "file.reserve.min_supply must be above 0 and at most 1"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("error should mention %q: %v", want, err)
		}
	}
}

func TestEnvFileNeverOverridesTheEnvironment(t *testing.T) {
	t.Setenv("KEPT_VALUE", "from-environment")
	path := writeFile(t, ".env", "# comment\nKEPT_VALUE=from-file\nNEW_VALUE=\"quoted\"\n")
	t.Cleanup(func() { os.Unsetenv("NEW_VALUE") })
	if err := loadEnvFile(path); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("KEPT_VALUE") != "from-environment" || os.Getenv("NEW_VALUE") != "quoted" {
		t.Fatalf("got %q and %q", os.Getenv("KEPT_VALUE"), os.Getenv("NEW_VALUE"))
	}
}

func TestByteSizeUnits(t *testing.T) {
	path := writeFile(t, "config.yaml", "file: {read_ahead: 64MiB, chunk_size: 2KiB, tail_check: 10}")
	cfg := &Config{}
	raw, _ := os.ReadFile(path)
	if err := decodeInto(raw, cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.File.ReadAhead != 64<<20 || cfg.File.ChunkSize != 2<<10 || cfg.File.TailCheck != 10 {
		t.Fatalf("sizes = %+v", cfg.File)
	}
	if err := decodeInto([]byte("file: {read_ahead: 5TB}"), &Config{}); err == nil {
		t.Fatal("an unknown unit should be rejected")
	}
}

func TestExampleConfigurationIsValid(t *testing.T) {
	for name, value := range map[string]string{
		"LISTEN": ":1", "PUBLIC_URL": "", "PROXY_USER": "viewer", "PROXY_PASSWORD": "secret",
		"PROVIDER_ONE_URL": "https://one.example", "PROVIDER_ONE_USER": "user", "PROVIDER_ONE_PASSWORD": "secret",
		"PROVIDER_TWO_URL": "https://two.example", "PROVIDER_TWO_USER": "user", "PROVIDER_TWO_PASSWORD": "secret",
	} {
		t.Setenv(name, value)
	}
	if _, err := Load(filepath.Join("..", "..", "config.example.yaml")); err != nil {
		t.Fatal(err)
	}
}

func TestRankingNeedsItsSettingsOnlyWhenOn(t *testing.T) {
	if err := (&Config{}).Validate(); err != nil && strings.Contains(err.Error(), "ranking") {
		t.Fatalf("ranking off should need nothing: %v", err)
	}
	err := (&Config{Ranking: Ranking{Weight: 15}}).Validate()
	for _, want := range []string{"ranking.half_life must be positive", "ranking.trial must be positive"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("error should mention %q: %v", want, err)
		}
	}
	if err := (&Config{Ranking: Ranking{Weight: -1}}).Validate(); err == nil || !strings.Contains(err.Error(), "ranking.weight must not be negative") {
		t.Fatalf("error = %v", err)
	}
	if err := (&Config{File: File{RaceAfter: -1}}).Validate(); err == nil || !strings.Contains(err.Error(), "file.race_after must not be negative") {
		t.Fatalf("error = %v", err)
	}
}

func TestChannelTagsMustNameAnAccount(t *testing.T) {
	cfg := &Config{
		Accounts: []Account{{Name: "mitvhogar", URL: "https://provider.example", Username: "u", Password: "p"}},
		Catalog:  Catalog{ChannelTags: map[string]string{"mitvhogar": "MH", "gone": "GO", "blank": " "}},
	}
	err := cfg.Validate()
	for _, want := range []string{`unknown account "gone"`, `unknown account "blank"`, `account "blank" an empty tag`} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("error should mention %q: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), `"mitvhogar"`) {
		t.Fatalf("a tag for a known account was refused: %v", err)
	}
}

func TestChannelsSplitByAccountOnlyWhenChannelsJoin(t *testing.T) {
	cfg := &Config{Catalog: Catalog{Merge: Merge{LivePerAccount: true}}}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "live_per_account needs catalog.merge.live") {
		t.Fatalf("error should explain that live_per_account needs live: %v", err)
	}
	cfg.Catalog.Merge.Live = true
	if err := cfg.Validate(); err != nil && strings.Contains(err.Error(), "live_per_account") {
		t.Fatalf("live_per_account with live was refused: %v", err)
	}
}

func TestASectionsMovesByNameComeBeforeTheSharedOnes(t *testing.T) {
	shared, live := NamedCategory{Pattern: "news", Category: "News"}, NamedCategory{Pattern: "win", Category: "Sports"}
	categories := Categories{ByName: []NamedCategory{shared}, Sections: map[string]CategorySection{"live": {ByName: []NamedCategory{live}}}}
	if got := categories.For("live").ByName; !slices.Equal(got, []NamedCategory{live, shared}) {
		t.Fatalf("live rules = %v, want the section's before the shared ones", got)
	}
	if got := categories.For("vod").ByName; !slices.Equal(got, []NamedCategory{shared}) {
		t.Fatalf("vod rules = %v, want only the shared ones", got)
	}
}

func TestAnAdminLoginNeedsAStrongPassword(t *testing.T) {
	for _, admin := range []Admin{{Username: "admin", Password: "short"}, {Password: "long enough password"}} {
		cfg := &Config{Admin: admin}
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "admin needs a username and a password") {
			t.Fatalf("%+v: error = %v", admin, err)
		}
	}
	cfg := &Config{Admin: Admin{Username: "admin", Password: "long enough password"}}
	if err := cfg.Validate(); err != nil && strings.Contains(err.Error(), "admin") {
		t.Fatalf("error = %v", err)
	}
	if err := (&Config{}).Validate(); err != nil && strings.Contains(err.Error(), "admin") {
		t.Fatalf("without an admin login the panel is off, not wrong: %v", err)
	}
}

func TestCORSAndArtworkSettingsAreChecked(t *testing.T) {
	cfg := &Config{Server: Server{ProxyImages: "always", CORS: CORS{
		Origins: []string{"https://Player.Example/", "player.example", "https://*.tv.example:8443", "*"},
		Headers: []string{"X-Token", "X Token", "*"},
		MaxAge:  -1,
	}}}
	err := cfg.Validate()
	for _, want := range []string{
		"server.proxy_images must be browsers, all or off",
		`server.cors.origins has "player.example"`,
		`server.cors.headers has "X Token"`,
		"server.cors.max_age must not be negative",
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("error should mention %q: %v", want, err)
		}
	}
	for _, accepted := range []string{"Player.Example", "tv.example:8443", `"*"`, "X-Token"} {
		if strings.Contains(err.Error(), accepted) {
			t.Fatalf("error should accept %s: %v", accepted, err)
		}
	}
	if cfg.Server.CORS.Origins[0] != "https://player.example" {
		t.Fatalf("origin kept as %q", cfg.Server.CORS.Origins[0])
	}

	for mode, wantError := range map[string]bool{ImagesAll: true, ImagesBrowsers: true, ImagesOff: false, "": false} {
		err := (&Config{Server: Server{ProxyImages: mode}}).Validate()
		if mentions := err != nil && strings.Contains(err.Error(), "needs server.public_url"); mentions != wantError {
			t.Fatalf("proxy_images %q without public_url: %v", mode, err)
		}
	}
}
