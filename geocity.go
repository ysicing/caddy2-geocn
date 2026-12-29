package geocn

import (
	"encoding/binary"
	"fmt"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/caddyconfig/httpcaddyfile"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"github.com/lionsoul2014/ip2region/binding/golang/xdb"
	"go.uber.org/zap"
)

var (
	_ caddy.Module                      = (*GeoCity)(nil)
	_ caddyhttp.RequestMatcherWithError = (*GeoCity)(nil)
	_ caddy.Provisioner                 = (*GeoCity)(nil)
	_ caddy.Validator                   = (*GeoCity)(nil)
	_ caddyfile.Unmarshaler             = (*GeoCity)(nil)

	_ caddy.Module       = (*GeoCityApp)(nil)
	_ caddy.App          = (*GeoCityApp)(nil)
	_ caddy.Provisioner  = (*GeoCityApp)(nil)
	_ caddy.Validator    = (*GeoCityApp)(nil)
	_ caddy.CleanerUpper = (*GeoCityApp)(nil)
)

const (
	ip2regionIPv4RemoteFile = "https://gh.dev.438250.xyz/https://github.com/lionsoul2014/ip2region/raw/master/data/ip2region_v4.xdb"
	ip2regionIPv6RemoteFile = "https://gh.dev.438250.xyz/https://github.com/lionsoul2014/ip2region/raw/master/data/ip2region_v6.xdb"
)

func init() {
	caddy.RegisterModule(GeoCityApp{})
	caddy.RegisterModule(GeoCity{})
	httpcaddyfile.RegisterGlobalOption("geocity", parseGeoCityAppCaddyfile)
}

// GeoCityApp is the global app module that manages shared ip2region resources.
type GeoCityApp struct {
	Interval     caddy.Duration `json:"interval,omitempty"`
	Timeout      caddy.Duration `json:"timeout,omitempty"`
	IPv4Source   string         `json:"ipv4_source,omitempty"`
	IPv6Source   string         `json:"ipv6_source,omitempty"`
	EnableCache  *bool          `json:"enable_cache,omitempty"`
	CacheTTL     caddy.Duration `json:"cache_ttl,omitempty"`
	CacheMaxSize int            `json:"cache_max_size,omitempty"`

	ctx           caddy.Context
	lock          *sync.RWMutex
	searcherIPv4  *xdb.Searcher
	searcherIPv6  *xdb.Searcher
	localIPv4File string
	localIPv6File string
	logger        *zap.Logger
	cache         *cityCache
	httpClient    *http.Client
}

// GeoCity is a lightweight matcher that references the global GeoCityApp.
type GeoCity struct {
	Regions []string `json:"regions,omitempty"`

	app         *GeoCityApp
	logger      *zap.Logger
	allKeywords [][]string
}

// cityCache is a TTL cache for IP region lookups.
type cityCache = Cache[string]

// newCityCache creates a new city cache.
func newCityCache(maxSize int, ttl time.Duration) *cityCache {
	return NewCache[string](maxSize, ttl)
}

func (GeoCityApp) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "geocity",
		New: func() caddy.Module { return new(GeoCityApp) },
	}
}

func (GeoCity) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "http.matchers.geocity",
		New: func() caddy.Module { return new(GeoCity) },
	}
}

func (app *GeoCityApp) Provision(ctx caddy.Context) error {
	app.ctx = ctx
	app.lock = new(sync.RWMutex)
	app.logger = ctx.Logger()

	if app.Timeout == 0 {
		app.Timeout = caddy.Duration(30 * time.Second)
	}
	app.httpClient = newHTTPClient(time.Duration(app.Timeout))

	if app.IPv4Source == "" {
		app.IPv4Source = ip2regionIPv4RemoteFile
	}
	if app.IPv6Source == "" {
		app.IPv6Source = ip2regionIPv6RemoteFile
	}

	if app.Interval == 0 {
		app.Interval = caddy.Duration(24 * time.Hour)
	}

	if app.EnableCache == nil {
		enableCache := true
		app.EnableCache = &enableCache
	}

	if *app.EnableCache {
		if app.CacheMaxSize <= 0 {
			app.CacheMaxSize = 10000
		}
		if app.CacheTTL == 0 {
			app.CacheTTL = caddy.Duration(5 * time.Minute)
		}
		app.logger.Info("City cache enabled",
			zap.Duration("ttl", time.Duration(app.CacheTTL)),
			zap.Int("max_size", app.CacheMaxSize))
	}

	return nil
}

// Validate implements caddy.Validator.
func (app *GeoCityApp) Validate() error {
	if app.Interval <= 0 {
		return fmt.Errorf("geocity: interval must be positive")
	}
	if app.IPv4Source != "" && !isHTTPSource(app.IPv4Source) {
		if _, err := os.Stat(app.IPv4Source); err != nil {
			return fmt.Errorf("geocity: ipv4_source file not found: %s", app.IPv4Source)
		}
	}
	if app.IPv6Source != "" && !isHTTPSource(app.IPv6Source) {
		if _, err := os.Stat(app.IPv6Source); err != nil {
			return fmt.Errorf("geocity: ipv6_source file not found: %s", app.IPv6Source)
		}
	}
	return nil
}

func (app *GeoCityApp) Start() error {
	// Create cache directory in Start() to avoid side effects during caddy validate
	caddyDir := caddy.AppDataDir()
	cacheDir := filepath.Join(caddyDir, "geocity")
	if err := os.MkdirAll(cacheDir, 0750); err != nil {
		return fmt.Errorf("failed to create cache directory: %w", err)
	}
	app.localIPv4File = filepath.Join(cacheDir, "ipv4.xdb")
	app.localIPv6File = filepath.Join(cacheDir, "ipv6.xdb")

	if app.EnableCache != nil && *app.EnableCache {
		app.cache = newCityCache(app.CacheMaxSize, time.Duration(app.CacheTTL))
	}

	if err := app.loadDatabase(app.IPv4Source, app.localIPv4File, xdb.IPv4, &app.searcherIPv4); err != nil {
		app.logger.Warn("failed to load IPv4 database",
			zap.String("source", app.IPv4Source),
			zap.Error(err))
	}

	if err := app.loadDatabase(app.IPv6Source, app.localIPv6File, xdb.IPv6, &app.searcherIPv6); err != nil {
		app.logger.Warn("failed to load IPv6 database",
			zap.String("source", app.IPv6Source),
			zap.Error(err))
	}

	if app.searcherIPv4 == nil && app.searcherIPv6 == nil {
		return fmt.Errorf("failed to load any IP database (neither IPv4 nor IPv6)")
	}

	// Only start background goroutines after all error checks pass
	if app.cache != nil {
		go app.cache.Cleanup(app.ctx)
	}
	go app.periodicUpdate()
	return nil
}

func (app *GeoCityApp) Stop() error {
	return nil
}

func (app *GeoCityApp) Cleanup() error {
	app.lock.Lock()
	defer app.lock.Unlock()

	if app.searcherIPv4 != nil {
		app.searcherIPv4.Close()
		app.searcherIPv4 = nil
	}
	if app.searcherIPv6 != nil {
		app.searcherIPv6.Close()
		app.searcherIPv6 = nil
	}
	return nil
}

// openXDBFromFile loads an xdb file entirely into memory and returns a Searcher.
// This avoids holding file handles open, which prevents os.Rename failures on Windows.
func openXDBFromFile(version *xdb.Version, path string) (*xdb.Searcher, error) {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	return openXDB(version, data)
}

func openXDB(version *xdb.Version, data []byte) (*xdb.Searcher, error) {
	if err := validateXDB(version, data); err != nil {
		return nil, err
	}
	return xdb.NewWithBuffer(version, data)
}

// NewWithBuffer 直接接受字节，查询时才按文件内的指针切片。发布查询器前检查所有可访问的边界。
func validateXDB(version *xdb.Version, data []byte) error {
	header, err := xdb.LoadHeaderFromBuff(data)
	if err != nil {
		return fmt.Errorf("read xdb header: %w", err)
	}
	actual, err := xdb.VersionFromHeader(header)
	if err != nil {
		return fmt.Errorf("read xdb version: %w", err)
	}
	if actual != version {
		return fmt.Errorf("expected %s database, got %s", version.Name, actual.Name)
	}
	if header.IndexPolicy != xdb.VectorIndexPolicy || (header.Version == xdb.Structure30 && header.RuntimePtrBytes != 4) {
		return fmt.Errorf("unsupported xdb index format")
	}

	const dataStart = xdb.HeaderInfoLength + xdb.VectorIndexRows*xdb.VectorIndexCols*xdb.VectorIndexSize
	first, last := int(header.StartIndexPtr), int(header.EndIndexPtr)
	step := version.SegmentIndexSize
	if first < dataStart || last < first || last > len(data)-step || (last-first)%step != 0 {
		return fmt.Errorf("invalid xdb segment range %d..%d", first, last)
	}
	for pos := xdb.HeaderInfoLength; pos < dataStart; pos += xdb.VectorIndexSize {
		start := int(binary.LittleEndian.Uint32(data[pos:]))
		end := int(binary.LittleEndian.Uint32(data[pos+4:]))
		if start == 0 && end == 0 {
			continue
		}
		// 上游生成的最后一个向量允许结束指针指向最后一条记录之后。
		if pos == dataStart-xdb.VectorIndexSize && end == last+step && end == len(data) {
			end = last
		}
		if start < first || end < start || end > last || (start-first)%step != 0 || (end-first)%step != 0 {
			return fmt.Errorf("invalid xdb vector at offset %d", pos)
		}
	}
	// 每条段索引的末尾是地区数据长度（2 字节）和偏移（4 字节）。
	for pos := first; pos <= last; pos += step {
		length := int(binary.LittleEndian.Uint16(data[pos+step-6:]))
		offset := int(binary.LittleEndian.Uint32(data[pos+step-4:]))
		if length > 0 && (offset < dataStart || offset > first-length) {
			return fmt.Errorf("invalid xdb region at segment offset %d", pos)
		}
	}
	return nil
}

func (app *GeoCityApp) loadDatabase(source, cacheFile string, version *xdb.Version, searcher **xdb.Searcher) error {
	s, err := openXDBFromFile(version, cacheFile)
	if err != nil {
		return app.updateDatabase(source, cacheFile, version, searcher)
	}
	app.replaceSearcher(searcher, s)
	app.logger.Debug("loaded database from cache",
		zap.String("cache", cacheFile),
		zap.String("source", source))
	return nil
}

func (app *GeoCityApp) replaceSearcher(searcher **xdb.Searcher, next *xdb.Searcher) {
	app.lock.Lock()
	oldSearcher := *searcher
	*searcher = next
	app.lock.Unlock()

	if oldSearcher != nil {
		oldSearcher.Close()
	}
}

func (app *GeoCityApp) updateDatabase(source, localFile string, version *xdb.Version, searcher **xdb.Searcher) error {
	path := source
	remote := isHTTPSource(source)
	if remote {
		ctx, cancel := getContextWithTimeout(app.ctx, app.Timeout)
		defer cancel()
		tempFile, err := downloadToTemp(ctx, app.httpClient, source, localFile)
		if err != nil {
			return fmt.Errorf("download %s database failed: %w", version.Name, err)
		}
		defer os.Remove(tempFile)
		path = tempFile
	}

	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return fmt.Errorf("read %s database: %w", version.Name, err)
	}
	s, err := openXDB(version, data)
	if err != nil {
		return fmt.Errorf("invalid %s database file: %w", version.Name, err)
	}
	if remote {
		if err := os.Rename(path, localFile); err != nil {
			s.Close()
			return fmt.Errorf("replace %s database file failed: %w", version.Name, err)
		}
	} else if err := cacheLocalDatabase(localFile, data); err != nil {
		app.logger.Debug("failed to copy database to cache, using source directly",
			zap.String("source", source), zap.Error(err))
		if version == xdb.IPv4 {
			app.localIPv4File = source
		} else {
			app.localIPv6File = source
		}
		localFile = source
	}

	app.replaceSearcher(searcher, s)
	app.logger.Info(version.Name+" database updated successfully", zap.String("file", localFile))
	return nil
}

func (app *GeoCityApp) periodicUpdate() {
	ticker := time.NewTicker(time.Duration(app.Interval))
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			app.tryUpdateSource(app.IPv4Source, app.localIPv4File, xdb.IPv4, &app.searcherIPv4)
			app.tryUpdateSource(app.IPv6Source, app.localIPv6File, xdb.IPv6, &app.searcherIPv6)
		case <-app.ctx.Done():
			return
		}
	}
}

func (app *GeoCityApp) tryUpdateSource(source, localFile string, version *xdb.Version, searcher **xdb.Searcher) {
	if !isHTTPSource(source) {
		return
	}

	// 单栈启动后，另一份损坏缓存的修改时间不能阻止重试。
	app.lock.RLock()
	loaded := *searcher != nil
	app.lock.RUnlock()
	if loaded {
		ctx, cancel := getContextWithTimeout(app.ctx, app.Timeout)
		defer cancel()
		ok, err := checkRemoteUpdate(ctx, app.httpClient, source, localFile, time.Duration(app.Interval))
		if err != nil {
			app.logger.Warn("check "+version.Name+" update failed", zap.Error(err))
			return
		}
		if !ok {
			return
		}
	}
	if err := app.updateDatabase(source, localFile, version, searcher); err != nil {
		app.logger.Error("update "+version.Name+" database failed", zap.Error(err))
	}
}

func (app *GeoCityApp) lookupRegion(host string) string {
	nip, err := netip.ParseAddr(host)
	if err != nil || !nip.IsValid() || checkPrivateAddr(nip) {
		return ""
	}

	if app.cache != nil {
		if region, found := app.cache.Get(host); found {
			return region
		}
	}

	app.lock.RLock()
	searcher := app.searcherIPv6
	if nip.Is4() || nip.Is4In6() {
		searcher = app.searcherIPv4
	}
	if searcher == nil {
		app.lock.RUnlock()
		return ""
	}
	// 仅适用于 NewWithBuffer：缓冲区只读共享，复制查询器隔离可变 ioCount。
	// 保持读锁到查询结束，避免更新或 Cleanup 与查询交错。
	query := *searcher
	region, err := query.Search(nip.Unmap().AsSlice())
	app.lock.RUnlock()

	if err != nil {
		if ce := app.logger.Check(zap.DebugLevel, "failed to search IP location"); ce != nil {
			ce.Write(zap.String("ip", host), zap.Error(err))
		}
		return ""
	}

	// 与国家查询一致，只缓存成功结果（包括空结果）。
	if app.cache != nil {
		app.cache.Set(host, region)
	}

	return region
}

// --- GeoCity matcher ---

func (g *GeoCity) Provision(ctx caddy.Context) error {
	g.logger = ctx.Logger()
	g.allKeywords = make([][]string, len(g.Regions))
	for i, keyword := range g.Regions {
		g.allKeywords[i] = strings.Split(keyword, "+")
	}

	appModule, err := ctx.App("geocity")
	if err != nil {
		return fmt.Errorf("failed to get geocity app: %w", err)
	}

	var ok bool
	g.app, ok = appModule.(*GeoCityApp)
	if !ok {
		return fmt.Errorf("geocity app has wrong type")
	}

	return nil
}

// Validate implements caddy.Validator.
func (g *GeoCity) Validate() error {
	if len(g.allKeywords) == 0 {
		return fmt.Errorf("geocity matcher: at least one region, province, or city keyword must be specified")
	}
	return nil
}

// UnmarshalCaddyfile implements caddyfile.Unmarshaler. Syntax:
//
//	geocity {
//	    regions       <keyword> [<keyword>...]
//	}
func (g *GeoCity) UnmarshalCaddyfile(d *caddyfile.Dispenser) error {
	for d.Next() {
		for n := d.Nesting(); d.NextBlock(n); {
			switch d.Val() {
			case "regions":
				args := d.RemainingArgs()
				if len(args) == 0 {
					return d.ArgErr()
				}
				g.Regions = append(g.Regions, args...)
			default:
				return d.ArgErr()
			}
		}
	}
	return nil
}

// matchRegion checks if the region string matches any of the configured keywords.
// A keyword containing "+" requires all parts to be present (AND logic).
// Multiple keywords are OR'd together.
func (g *GeoCity) matchRegion(region string) bool {
	if len(g.allKeywords) == 0 {
		return true
	}

	for _, parts := range g.allKeywords {
		allMatch := true
		for _, part := range parts {
			if part != "" && !strings.Contains(region, part) {
				allMatch = false
				break
			}
		}
		if allMatch {
			return true
		}
	}

	return false
}

func (g *GeoCity) MatchWithError(r *http.Request) (bool, error) {
	return g.Match(r), nil
}

func (g *GeoCity) Match(r *http.Request) bool {
	if g.app == nil {
		g.logger.Error("geocity app not initialized")
		return false
	}

	host, raw := extractClientIP(r)
	if host == "" {
		return false
	}

	region := g.app.lookupRegion(host)
	country, _, _ := strings.Cut(region, "|")
	matched := region != "" && strings.TrimSpace(country) == "中国" && g.matchRegion(region)

	if ce := g.logger.Check(zap.DebugLevel, "geocity match result"); ce != nil {
		ce.Write(
			zap.String("client_ip", raw),
			zap.String("region", region),
			zap.Bool("matched", matched))
	}

	return matched
}

// parseGeoCityAppCaddyfile parses the global geocity option.
//
//	{
//	    geocity {
//	        interval 24h
//	        timeout 30s
//	        ipv4_source <url_or_path>
//	        ipv6_source <url_or_path>
//	        cache ttl 5m size 10000
//	        # or: cache off
//	    }
//	}
func parseGeoCityAppCaddyfile(d *caddyfile.Dispenser, _ any) (any, error) {
	app := new(GeoCityApp)

	for d.Next() {
		for n := d.Nesting(); d.NextBlock(n); {
			switch d.Val() {
			case "interval":
				if !d.NextArg() {
					return nil, d.ArgErr()
				}
				val, err := caddy.ParseDuration(d.Val())
				if err != nil {
					return nil, err
				}
				app.Interval = caddy.Duration(val)
			case "timeout":
				if !d.NextArg() {
					return nil, d.ArgErr()
				}
				val, err := caddy.ParseDuration(d.Val())
				if err != nil {
					return nil, err
				}
				app.Timeout = caddy.Duration(val)
			case "ipv4_source":
				if !d.NextArg() {
					return nil, d.ArgErr()
				}
				app.IPv4Source = d.Val()
			case "ipv6_source":
				if !d.NextArg() {
					return nil, d.ArgErr()
				}
				app.IPv6Source = d.Val()
			case "cache":
				if err := parseCacheBlock(d, &app.EnableCache, &app.CacheTTL, &app.CacheMaxSize); err != nil {
					return nil, err
				}
				if app.EnableCache != nil && !*app.EnableCache {
					continue
				}
			default:
				return nil, d.ArgErr()
			}
		}
	}

	return httpcaddyfile.App{
		Name:  "geocity",
		Value: caddyconfig.JSON(app, nil),
	}, nil
}
