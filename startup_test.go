package geocn

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig"
	"github.com/lionsoul2014/ip2region/binding/golang/xdb"
	"go.uber.org/zap"
	"testing/synctest"
)

func provisionApp(t *testing.T, app interface {
	caddy.Provisioner
	caddy.Validator
	caddy.CleanerUpper
}) {
	t.Helper()
	if err := app.Provision(caddy.Context{Context: t.Context()}); err != nil {
		t.Fatal(err)
	}
	if err := app.Validate(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := app.Cleanup(); err != nil {
			t.Error(err)
		}
	})
}

func TestMatcherStartup(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		cn := &GeoCNApp{Source: fixturePath(t, "Country.mmdb")}
		city := &GeoCityApp{IPv4Source: fixturePath(t, "ip2region_v4.xdb"), IPv6Source: fixturePath(t, "ip2region_v6.xdb")}
		provisionApp(t, cn)
		provisionApp(t, city)
		cnMatcher := &GeoCN{app: cn, logger: zap.NewNop()}
		cityMatcher := &GeoCity{app: city, logger: zap.NewNop(), allKeywords: [][]string{{"中国"}}}
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "114.114.114.114:443"
		results := make(chan bool, 2)
		go func() { results <- cnMatcher.Match(req) }()
		go func() { results <- cityMatcher.Match(req) }()
		synctest.Wait()
		if len(results) != 0 {
			t.Error("matcher returned before startup")
		}
		ctx, cancel := context.WithCancel(req.Context())
		cancel()
		if _, err := cnMatcher.MatchWithError(req.WithContext(ctx)); !errors.Is(err, context.Canceled) {
			t.Errorf("expected canceled wait, got %v", err)
		}
		if err := cn.Start(); err != nil {
			t.Fatal(err)
		}
		if err := city.Start(); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if !<-results {
				t.Error("expected match after startup")
			}
		}
	})
}

func TestFailedStartupUnblocksMatcher(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	source := filepath.Join(t.TempDir(), "invalid.mmdb")
	if err := os.WriteFile(source, nil, 0600); err != nil {
		t.Fatal(err)
	}
	app := &GeoCNApp{Source: source}
	provisionApp(t, app)
	if err := app.Start(); err == nil {
		t.Fatal("invalid database accepted")
	}
	matcher := &GeoCN{app: app, logger: zap.NewNop()}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	if _, err := matcher.MatchWithError(req); err == nil {
		t.Fatal("startup failure reported as a normal non-match")
	}
}

func TestDatabaseSourceChange(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	var downloads atomic.Int32
	fixture := fixturePath(t, "Country.mmdb")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downloads.Add(1)
		http.ServeFile(w, r, fixture)
	}))
	defer server.Close()
	for _, path := range []string{"/a", "/a", "/b"} {
		app := &GeoCNApp{Source: server.URL + path}
		provisionApp(t, app)
		if err := app.Start(); err != nil {
			t.Fatal(err)
		}
	}
	if got := downloads.Load(); got != 2 {
		t.Errorf("expected one download per source, got %d", got)
	}

	// 切到本地源后，旧的有效缓存不能掩盖本地源错误。
	source := filepath.Join(t.TempDir(), "local.mmdb")
	if err := os.WriteFile(source, nil, 0600); err != nil {
		t.Fatal(err)
	}
	local := &GeoCNApp{Source: source}
	provisionApp(t, local)
	if err := local.Start(); err == nil {
		t.Error("invalid local source hidden by old cache")
	}
}

func TestLegacyCacheRetry(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	dir := filepath.Join(caddy.AppDataDir(), "geocn")
	if err := os.MkdirAll(dir, 0750); err != nil {
		t.Fatal(err)
	}
	copyTestFile(t, fixturePath(t, "Country.mmdb"), filepath.Join(dir, "Country.mmdb"))
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	app := &GeoCNApp{Source: server.URL}
	provisionApp(t, app)
	if err := app.Start(); err != nil {
		t.Fatal(err)
	}
	if app.lookupCountry("114.114.114.114") != "CN" {
		t.Fatal("expected valid legacy database during outage")
	}
	if retry, err := app.checkNeedUpdate(t.Context()); !retry || err != nil {
		t.Fatalf("expected retry for missing source-specific cache, got %v, %v", retry, err)
	}
}

func TestGeoCitySourceChange(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	v4 := fixturePath(t, "ip2region_v4.xdb")
	v6 := fixturePath(t, "ip2region_v6.xdb")
	var downloads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downloads.Add(1)
		http.ServeFile(w, r, v4)
	}))
	defer server.Close()

	for _, source := range []string{server.URL + "/a", server.URL + "/b", v4} {
		app := &GeoCityApp{IPv4Source: source, IPv6Source: v6}
		provisionApp(t, app)
		if err := app.Start(); err != nil {
			t.Fatal(err)
		}
		if app.searcherIPv4 == nil || app.searcherIPv6 == nil || app.localIPv6File != v6 {
			t.Fatal("expected both databases and direct use of the local IPv6 file")
		}
		if source == v4 && app.localIPv4File != v4 {
			t.Error("old HTTP cache took precedence over local IPv4 file")
		}
	}
	if got := downloads.Load(); got != 2 {
		t.Errorf("expected one download per IPv4 source, got %d", got)
	}
}

func TestGeoCityLegacyCacheRetry(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	dir := filepath.Join(caddy.AppDataDir(), "geocity")
	if err := os.MkdirAll(dir, 0750); err != nil {
		t.Fatal(err)
	}
	fixture := fixturePath(t, "ip2region_v4.xdb")
	copyTestFile(t, fixture, filepath.Join(dir, "ipv4.xdb"))
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 || r.URL.Path == "/unavailable" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		http.ServeFile(w, r, fixture)
	}))
	defer server.Close()
	app := &GeoCityApp{IPv4Source: server.URL, IPv6Source: fixturePath(t, "ip2region_v6.xdb")}
	provisionApp(t, app)
	if err := app.Start(); err != nil {
		t.Fatal(err)
	}
	if app.lookupRegion("114.114.114.114") == "" {
		t.Fatal("legacy IPv4 database unavailable")
	}
	if err := app.tryUpdateSource(t.Context(), server.URL, app.localIPv4File, xdb.IPv4, &app.searcherIPv4); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(app.localIPv4File); err != nil || attempts.Load() != 2 {
		t.Fatalf("failed to refresh legacy database: attempts=%d err=%v", attempts.Load(), err)
	}

	next := &GeoCityApp{IPv4Source: server.URL + "/unavailable", IPv6Source: app.IPv6Source}
	provisionApp(t, next)
	if err := next.Start(); err != nil {
		t.Fatal(err)
	}
	if next.searcherIPv4 != nil || next.searcherIPv6 == nil {
		t.Fatal("expected only IPv6 after changing to an unavailable IPv4 source")
	}
}

func TestRemoteUpdateWithoutHEAD(t *testing.T) {
	for _, status := range []int{405, 501, 500} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
		}))
		update, err := checkRemoteUpdate(t.Context(), server.Client(), server.URL, remoteVersion{})
		if status == 500 {
			if err == nil || update {
				t.Error("expected server error")
			}
		} else if err != nil || !update {
			t.Errorf("HEAD %d: update=%v, err=%v", status, update, err)
		}
		server.Close()
	}
}

func TestDatabaseErrorsOmitSignedURL(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	app := &GeoCNApp{Source: server.URL + "/db?signature=test-signature"}
	provisionApp(t, app)
	app.localFile = filepath.Join(t.TempDir(), "Country.mmdb")
	check := func(ctx context.Context) {
		t.Helper()
		_, headErr := checkRemoteUpdate(ctx, app.httpClient, app.Source, remoteVersion{})
		getErr := app.updateGeoFile(ctx)
		for _, err := range []error{headErr, getErr} {
			if err == nil || strings.Contains(err.Error(), "test-signature") {
				t.Errorf("expected a redacted error, got %v", err)
			}
			if ctx.Err() != nil && !errors.Is(err, ctx.Err()) {
				t.Errorf("lost cancellation: %v", err)
			}
		}
	}
	check(t.Context())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	check(ctx)
}

func TestCaddyfileValidation(t *testing.T) {
	validate := func(input string) error {
		raw, _, err := caddyconfig.GetAdapter("caddyfile").Adapt([]byte(input), nil)
		if err != nil {
			return err
		}
		var cfg caddy.Config
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return err
		}
		return caddy.Validate(&cfg)
	}
	site := func(rule string) string {
		return "http://localhost:8080 {\n @geo " + rule + "\n respond @geo ok\n}\n"
	}
	for _, name := range []string{"geocn", "geocity"} {
		config := func(opt string) string {
			return "{\n " + name + " {\n " + opt + "\n }\n}\n" + site("geocn")
		}
		for _, opt := range []string{"cache size 123abc", "cache size -1", "cache size 0", "cache ttl -1m", "cache off size 22", "timeout -1s", "interval 1h extra"} {
			if validate(config(opt)) == nil {
				t.Errorf("%s accepted %q", name, opt)
			}
		}
		if err := validate(config("cache ttl 1m size 100")); err != nil {
			t.Error(err)
		}
	}
	for _, rule := range []string{"geocn extra", "geocity {\n regions \"\"\n }", "geocity {\n regions 北京 ++\n }"} {
		if validate(site(rule)) == nil {
			t.Errorf("accepted %q", rule)
		}
	}
	if err := validate(site("geocity {\n regions +河北++联通+\n }")); err != nil {
		t.Error(err)
	}
}

func TestJSONValidation(t *testing.T) {
	for _, name := range []string{"geocn", "geocity"} {
		for _, field := range []string{"timeout", "interval", "cache_ttl", "cache_max_size"} {
			raw, err := json.Marshal(map[string]int{field: -1})
			if err != nil {
				t.Fatal(err)
			}
			cfg := caddy.Config{AppsRaw: caddy.ModuleMap{name: raw}}
			if caddy.Validate(&cfg) == nil {
				t.Errorf("%s accepted negative %s", name, field)
			}
		}
	}
}

func TestSourceValidation(t *testing.T) {
	for _, field := range []string{"source", "ipv4_source", "ipv6_source"} {
		name := "geocity"
		if field == "source" {
			name = "geocn"
		}
		for _, source := range []string{"https://", "http:///file", "https://:1234/db", "https://invalid host/db", "https://example.org:99999/db", t.TempDir()} {
			raw, err := json.Marshal(map[string]string{field: source})
			if err != nil {
				t.Fatal(err)
			}
			cfg := caddy.Config{AppsRaw: caddy.ModuleMap{name: raw}}
			if caddy.Validate(&cfg) == nil {
				t.Errorf("%s accepted %q", field, source)
			}
		}
	}
}

func TestGeoCityRetryRecoveredFile(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	app := &GeoCityApp{IPv4Source: server.URL, IPv6Source: fixturePath(t, "ip2region_v6.xdb")}
	provisionApp(t, app)
	if err := app.Start(); err != nil {
		t.Fatal(err)
	}
	copyTestFile(t, fixturePath(t, "ip2region_v4.xdb"), app.localIPv4File)
	if err := app.tryUpdateSource(t.Context(), server.URL, app.localIPv4File, xdb.IPv4, &app.searcherIPv4); err != nil {
		t.Fatal(err)
	}
	if got := app.lookupRegion("114.114.114.114"); got == "" {
		t.Fatal("valid IPv4 cache ignored during recovery")
	}
}
