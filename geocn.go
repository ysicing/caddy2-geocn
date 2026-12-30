package geocn

import (
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/caddyconfig/httpcaddyfile"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"github.com/oschwald/geoip2-golang/v2"
	"go.uber.org/zap"
)

var (
	_ caddy.Module                      = (*GeoCN)(nil)
	_ caddyhttp.RequestMatcherWithError = (*GeoCN)(nil)
	_ caddy.Provisioner                 = (*GeoCN)(nil)
	_ caddyfile.Unmarshaler             = (*GeoCN)(nil)

	_ caddy.Module       = (*GeoCNApp)(nil)
	_ caddy.App          = (*GeoCNApp)(nil)
	_ caddy.Provisioner  = (*GeoCNApp)(nil)
	_ caddy.Validator    = (*GeoCNApp)(nil)
	_ caddy.CleanerUpper = (*GeoCNApp)(nil)
)

const remotefile = "https://gh.dev.438250.xyz/https://github.com/Hackl0us/GeoIP2-CN/raw/release/Country.mmdb"

func init() {
	caddy.RegisterModule(GeoCNApp{})
	caddy.RegisterModule(GeoCN{})
	httpcaddyfile.RegisterGlobalOption("geocn", parseGeoCNAppCaddyfile)
}

// GeoCNApp is the global app module that manages shared GeoIP resources.
type GeoCNApp struct {
	Interval     caddy.Duration `json:"interval,omitempty"`
	Timeout      caddy.Duration `json:"timeout,omitempty"`
	Source       string         `json:"source,omitempty"`
	EnableCache  *bool          `json:"enable_cache,omitempty"`
	CacheTTL     caddy.Duration `json:"cache_ttl,omitempty"`
	CacheMaxSize int            `json:"cache_max_size,omitempty"`

	startup    databaseStartup
	updates    databaseUpdates
	lock       *sync.RWMutex
	dbReader   *geoip2.Reader
	logger     *zap.Logger
	cache      *ipCache
	localFile  string
	loaded     os.FileInfo
	httpClient *http.Client
}

// GeoCN is a lightweight matcher that references the global GeoCNApp.
type GeoCN struct {
	app    *GeoCNApp
	logger *zap.Logger
}

// ipCache is a TTL cache for IP country lookups.
type ipCache = Cache[string]

// newIPCache creates a new IP cache.
func newIPCache(maxSize int, ttl time.Duration) *ipCache {
	return NewCache[string](maxSize, ttl)
}

func (GeoCNApp) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "geocn",
		New: func() caddy.Module { return new(GeoCNApp) },
	}
}

func (GeoCN) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "http.matchers.geocn",
		New: func() caddy.Module { return new(GeoCN) },
	}
}

func (app *GeoCNApp) Start() (err error) {
	defer func() { app.startup.finish(err) }()
	app.localFile = databasePath(app.Source, "geocn", "Country.mmdb")

	if app.EnableCache != nil && *app.EnableCache {
		app.cache = newIPCache(app.CacheMaxSize, time.Duration(app.CacheTTL))
	}

	if err := app.loadDatabase(); err != nil {
		return fmt.Errorf("failed to load GeoIP database: %w", err)
	}

	// Only start background goroutines after all error checks pass
	if app.cache != nil {
		app.updates.wg.Go(func() { app.cache.Cleanup(app.updates.ctx) })
	}
	if isHTTPSource(app.Source) {
		app.updates.watch(app.database(), time.Duration(app.Interval), app.updateGeoFile, app.logger)
	}
	return nil
}

func (app *GeoCNApp) Stop() error {
	app.updates.stop()
	return nil
}

func (app *GeoCNApp) Provision(ctx caddy.Context) error {
	app.updates.init(ctx.Context)
	app.startup.done = make(chan struct{})
	app.lock = new(sync.RWMutex)
	app.logger = ctx.Logger()

	if app.Source == "" {
		app.Source = remotefile
	}

	if app.Timeout == 0 {
		app.Timeout = caddy.Duration(30 * time.Second)
	}
	app.httpClient = newHTTPClient(time.Duration(app.Timeout))

	app.EnableCache = cacheEnabled(app.EnableCache, &app.CacheTTL, &app.CacheMaxSize)
	if *app.EnableCache {
		app.logger.Info("IP cache enabled",
			zap.Duration("ttl", time.Duration(app.CacheTTL)),
			zap.Int("max_size", app.CacheMaxSize))
	}

	if app.Interval == 0 {
		app.Interval = caddy.Duration(24 * time.Hour)
	}

	return nil
}

// openGeoIPFromFile loads a mmdb file entirely into memory and returns a Reader.
// This avoids holding file handles open, which prevents os.Rename failures on Windows.
func openGeoIPFromFile(path string) (*geoip2.Reader, error) {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	reader, err := geoip2.OpenBytes(data)
	if err != nil {
		return nil, err
	}
	// OpenBytes 也接受 ASN 等数据库。只验证查询能力，允许探测地址没有记录。
	if _, err := reader.Country(netip.IPv4Unspecified()); err != nil {
		_ = reader.Close()
		return nil, fmt.Errorf("database does not support country lookup: %w", err)
	}
	return reader, nil
}

func (app *GeoCNApp) database() databaseFile {
	return databaseFile{
		path:   app.localFile,
		loaded: &app.loaded,
		load: func(path string) error {
			reader, err := openGeoIPFromFile(path)
			if err != nil {
				return err
			}
			app.replaceReader(reader)
			return nil
		},
	}
}

func (app *GeoCNApp) loadDatabase() error {
	return app.database().start(app.updates.ctx, app.Source, "Country.mmdb", func() error {
		return app.updateGeoFile(app.updates.ctx)
	}, app.logger)
}

func (app *GeoCNApp) replaceReader(reader *geoip2.Reader) {
	app.lock.Lock()
	oldReader := app.dbReader
	app.dbReader = reader
	if app.cache != nil {
		app.cache.clear()
	}
	app.lock.Unlock()

	if oldReader != nil {
		if err := oldReader.Close(); err != nil {
			app.logger.Warn("close previous GeoIP database", zap.Error(err))
		}
	}
}

func (app *GeoCNApp) updateGeoFile(ctx context.Context) error {
	path, err := app.database().downloadToTemp(ctx, app.httpClient, app.Source)
	if err != nil {
		return fmt.Errorf("download GeoIP database: %w", err)
	}
	if path == "" {
		return nil
	}
	defer os.Remove(path)

	reader, err := openGeoIPFromFile(path)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	if err := os.Rename(path, app.localFile); err != nil {
		_ = reader.Close()
		return fmt.Errorf("replace database file failed: %w", err)
	}

	recordDownload(app.localFile, &app.loaded, app.logger)
	app.replaceReader(reader)
	app.logger.Info("GeoIP database updated successfully", zap.String("file", app.localFile))
	return nil
}

// Validate implements caddy.Validator.
func (app *GeoCNApp) Validate() error {
	if err := validateSettings(app.Interval, app.Timeout, app.CacheTTL, app.CacheMaxSize); err != nil {
		return fmt.Errorf("geocn: %w", err)
	}
	if err := validateSource(app.Source); err != nil {
		return fmt.Errorf("geocn: source: %w", err)
	}
	return nil
}

func (app *GeoCNApp) Cleanup() error {
	return app.Stop()
}

func (app *GeoCNApp) lookupCountry(host string) (string, error) {
	nip, err := netip.ParseAddr(host)
	if err != nil || !nip.IsValid() || checkPrivateAddr(nip) {
		return "", nil
	}

	if app.cache != nil {
		if country, found := app.cache.Get(host); found {
			return country, nil
		}
	}

	app.lock.RLock()
	defer app.lock.RUnlock()
	if app.dbReader == nil {
		return "", fmt.Errorf("GeoIP database not loaded")
	}
	// 纯 IPv4 库没有 IPv6 覆盖，映射地址仍应按 IPv4 查询。
	nip = nip.Unmap()
	if nip.Is6() && app.dbReader.Metadata().IPVersion == 4 {
		return "", nil
	}
	record, err := app.dbReader.Country(nip)
	if err != nil {
		return "", fmt.Errorf("lookup country: %w", err)
	}

	var country string
	if record != nil && record.HasData() {
		country = record.Country.ISOCode
	}
	// 成功但无数据的结果也按 TTL 缓存；查询错误不缓存。
	if app.cache != nil {
		app.cache.Set(host, country)
	}

	return country, nil
}

func (m *GeoCN) Provision(ctx caddy.Context) error {
	m.logger = ctx.Logger()

	appModule, err := ctx.App("geocn")
	if err != nil {
		return fmt.Errorf("failed to get geocn app: %w", err)
	}

	var ok bool
	m.app, ok = appModule.(*GeoCNApp)
	if !ok {
		return fmt.Errorf("geocn app has wrong type")
	}

	return nil
}

// UnmarshalCaddyfile implements caddyfile.Unmarshaler.
// The geocn matcher has no configuration of its own; all settings
// are on the global geocn app. Syntax:
//
//	geocn
func (m *GeoCN) UnmarshalCaddyfile(d *caddyfile.Dispenser) error {
	d.Next()
	if d.Next() {
		return d.ArgErr()
	}
	return nil
}

func (m *GeoCN) Match(r *http.Request) bool {
	matched, _ := m.MatchWithError(r)
	return matched
}

func (m *GeoCN) MatchWithError(r *http.Request) (bool, error) {
	if m.app == nil {
		return false, fmt.Errorf("geocn app not initialized")
	}
	if err := m.app.startup.wait(r.Context(), m.app.updates.ctx); err != nil {
		return false, err
	}

	host, raw := extractClientIP(r)
	if host == "" {
		return false, nil
	}

	country, err := m.app.lookupCountry(host)
	if err != nil {
		return false, err
	}
	matched := country == "CN"

	if ce := m.logger.Check(zap.DebugLevel, "geocn match result"); ce != nil {
		ce.Write(
			zap.String("client_ip", raw),
			zap.String("country", country),
			zap.Bool("is_cn", matched))
	}

	return matched, nil
}

// parseGeoCNAppCaddyfile parses the global geocn option.
//
//	{
//	    geocn {
//	        interval 24h
//	        timeout 30s
//	        source https://example.com/Country.mmdb
//	        cache ttl 5m size 10000
//	        # or: cache off (default)
//	    }
//	}
func parseGeoCNAppCaddyfile(d *caddyfile.Dispenser, existing any) (any, error) {
	if existing != nil {
		return nil, d.Err("duplicate geocn global option")
	}
	app := new(GeoCNApp)

	for d.Next() {
		if d.NextArg() {
			return nil, d.ArgErr()
		}
		for n := d.Nesting(); d.NextBlock(n); {
			switch d.Val() {
			case "interval":
				if err := parseDurationArg(d, &app.Interval); err != nil {
					return nil, err
				}
			case "timeout":
				if err := parseDurationArg(d, &app.Timeout); err != nil {
					return nil, err
				}
			case "source":
				if !d.AllArgs(&app.Source) || app.Source == "" {
					return nil, d.ArgErr()
				}
			case "cache":
				if err := parseCacheBlock(d, &app.EnableCache, &app.CacheTTL, &app.CacheMaxSize); err != nil {
					return nil, err
				}
			default:
				return nil, d.ArgErr()
			}
		}
	}

	return httpcaddyfile.App{
		Name:  "geocn",
		Value: caddyconfig.JSON(app, nil),
	}, nil
}
