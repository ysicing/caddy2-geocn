package geocn

import (
	"context"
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

	startup       databaseStartup
	updates       databaseUpdates
	lock          *sync.RWMutex
	searcherIPv4  *xdb.Searcher
	searcherIPv6  *xdb.Searcher
	localIPv4File string
	localIPv6File string
	loadedIPv4    os.FileInfo
	loadedIPv6    os.FileInfo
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
	app.updates.init(ctx.Context)
	app.startup.done = make(chan struct{})
	app.lock = new(sync.RWMutex)
	app.logger = ctx.Logger()

	// IPv6 库约 37 MB，总超时需给较慢的网络留出传输时间。
	if app.Timeout == 0 {
		app.Timeout = caddy.Duration(5 * time.Minute)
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

	app.EnableCache = cacheEnabled(app.EnableCache, &app.CacheTTL, &app.CacheMaxSize)
	if *app.EnableCache {
		app.logger.Info("City cache enabled",
			zap.Duration("ttl", time.Duration(app.CacheTTL)),
			zap.Int("max_size", app.CacheMaxSize))
	}

	return nil
}

// Validate implements caddy.Validator.
func (app *GeoCityApp) Validate() error {
	if err := validateSettings(app.Interval, app.Timeout, app.CacheTTL, app.CacheMaxSize); err != nil {
		return fmt.Errorf("geocity: %w", err)
	}
	if err := validateSource(app.IPv4Source); err != nil {
		return fmt.Errorf("geocity: ipv4_source: %w", err)
	}
	if err := validateSource(app.IPv6Source); err != nil {
		return fmt.Errorf("geocity: ipv6_source: %w", err)
	}
	return nil
}

func (app *GeoCityApp) Start() (err error) {
	defer func() { app.startup.finish(err) }()
	app.localIPv4File = databasePath(app.IPv4Source, "geocity", "ipv4.xdb")
	app.localIPv6File = databasePath(app.IPv6Source, "geocity", "ipv6.xdb")

	if app.EnableCache != nil && *app.EnableCache {
		app.cache = newCityCache(app.CacheMaxSize, time.Duration(app.CacheTTL))
	}

	databases := []struct {
		source   string
		file     string
		version  *xdb.Version
		searcher **xdb.Searcher
	}{
		{app.IPv4Source, app.localIPv4File, xdb.IPv4, &app.searcherIPv4},
		{app.IPv6Source, app.localIPv6File, xdb.IPv6, &app.searcherIPv6},
	}
	// 并行加载，避免一个慢源推迟另一个库。两者各自写入独立的查询器和文件信息。
	var loading sync.WaitGroup
	for _, db := range databases {
		loading.Go(func() {
			if err := app.loadDatabase(db.source, db.file, db.version, db.searcher); err != nil {
				app.logger.Warn("failed to load "+db.version.Name+" database", zap.String("file", db.file), zap.Error(err))
			}
		})
	}
	loading.Wait()

	if app.searcherIPv4 == nil && app.searcherIPv6 == nil {
		return fmt.Errorf("failed to load any IP database (neither IPv4 nor IPv6)")
	}

	// Only start background goroutines after all error checks pass
	if app.cache != nil {
		app.updates.wg.Go(func() { app.cache.Cleanup(app.updates.ctx) })
	}
	for _, db := range databases {
		if isHTTPSource(db.source) {
			file := app.database(db.file, db.version, db.searcher)
			app.updates.watch(file, time.Duration(app.Interval), func(ctx context.Context) error {
				return app.updateDatabase(ctx, db.source, db.file, db.version, db.searcher)
			}, app.logger)
		}
	}
	return nil
}

func (app *GeoCityApp) Stop() error {
	app.updates.stop()
	return nil
}

func (app *GeoCityApp) Cleanup() error {
	return app.Stop()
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
	indexed := false
	for pos := xdb.HeaderInfoLength; pos < dataStart; pos += xdb.VectorIndexSize {
		start := int(binary.LittleEndian.Uint32(data[pos:]))
		end := int(binary.LittleEndian.Uint32(data[pos+4:]))
		if start == 0 && end == 0 {
			continue
		}
		indexed = true
		// 上游生成的最后一个向量允许结束指针指向最后一条记录之后。
		if pos == dataStart-xdb.VectorIndexSize && end == last+step && end == len(data) {
			end = last
		}
		if start < first || end < start || end > last || (start-first)%step != 0 || (end-first)%step != 0 {
			return fmt.Errorf("invalid xdb vector at offset %d", pos)
		}
	}
	// 空索引的结构合法，但所有查询都会落空，不能让它替换可用的数据库。
	if !indexed {
		return fmt.Errorf("xdb vector index is empty")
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

func (app *GeoCityApp) loadedFile(version *xdb.Version) *os.FileInfo {
	if version == xdb.IPv4 {
		return &app.loadedIPv4
	}
	return &app.loadedIPv6
}

func (app *GeoCityApp) database(file string, version *xdb.Version, searcher **xdb.Searcher) databaseFile {
	return databaseFile{
		path:   file,
		loaded: app.loadedFile(version),
		load: func(path string) error {
			next, err := openXDBFromFile(version, path)
			if err != nil {
				return err
			}
			app.replaceSearcher(searcher, next)
			return nil
		},
	}
}

func (app *GeoCityApp) loadDatabase(source, file string, version *xdb.Version, searcher **xdb.Searcher) error {
	db := app.database(file, version, searcher)
	name := strings.ToLower(version.Name) + ".xdb"
	return db.start(app.updates.ctx, source, name, func() error {
		return app.updateDatabase(app.updates.ctx, source, file, version, searcher)
	}, app.logger)
}

func (app *GeoCityApp) replaceSearcher(searcher **xdb.Searcher, next *xdb.Searcher) {
	app.lock.Lock()
	oldSearcher := *searcher
	*searcher = next
	if app.cache != nil {
		app.cache.clear()
	}
	app.lock.Unlock()

	if oldSearcher != nil {
		oldSearcher.Close()
	}
}

func (app *GeoCityApp) updateDatabase(ctx context.Context, source, localFile string, version *xdb.Version, searcher **xdb.Searcher) error {
	db := app.database(localFile, version, searcher)
	path, err := db.downloadToTemp(ctx, app.httpClient, source)
	if err != nil {
		return fmt.Errorf("download %s database failed: %w", version.Name, err)
	}
	if path == "" {
		return nil
	}
	defer os.Remove(path)

	s, err := openXDBFromFile(version, path)
	if err != nil {
		return fmt.Errorf("invalid %s database file: %w", version.Name, err)
	}
	if err := os.Rename(path, localFile); err != nil {
		s.Close()
		return fmt.Errorf("replace %s database file failed: %w", version.Name, err)
	}

	recordDownload(localFile, db.loaded, app.logger)
	app.replaceSearcher(searcher, s)
	app.logger.Info(version.Name+" database updated successfully", zap.String("file", localFile))
	return nil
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
	defer app.lock.RUnlock()
	searcher := app.searcherIPv6
	if nip.Is4() || nip.Is4In6() {
		searcher = app.searcherIPv4
	}
	if searcher == nil {
		return ""
	}
	// 仅适用于 NewWithBuffer：缓冲区只读共享，复制查询器隔离可变 ioCount。
	// 保持读锁到查询结束，避免换库与查询交错。
	query := *searcher
	region, err := query.Search(nip.Unmap().AsSlice())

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

func regionParts(keyword string) []string {
	var parts []string
	for _, part := range strings.Split(keyword, "+") {
		if part = strings.TrimSpace(part); part != "" {
			parts = append(parts, part)
		}
	}
	return parts
}

func (g *GeoCity) Provision(ctx caddy.Context) error {
	g.logger = ctx.Logger()
	g.allKeywords = make([][]string, len(g.Regions))
	for i, keyword := range g.Regions {
		g.allKeywords[i] = regionParts(keyword)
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
	for _, parts := range g.allKeywords {
		if len(parts) == 0 {
			return fmt.Errorf("geocity matcher: region keyword must contain a non-empty term")
		}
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
		if d.NextArg() {
			return d.ArgErr()
		}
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
	// 新版 XDB 以“运营商|CN”结尾，旧版以运营商结尾。
	// 机构名称中的地名不代表 IP 所在地，运营商只匹配全名或去掉“中国”的简称。
	location, hasCN := strings.CutSuffix(region, "|CN")
	var provider string
	if i := strings.LastIndexByte(location, '|'); i >= 0 {
		location, provider = location[:i], location[i+1:]
	}
	shortName := strings.TrimPrefix(provider, "中国")
	for _, parts := range g.allKeywords {
		allMatch := len(parts) > 0
		for _, part := range parts {
			if hasCN && part == "CN" {
				continue
			}
			if !strings.Contains(location, part) && part != provider && part != shortName {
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

func (g *GeoCity) Match(r *http.Request) bool {
	matched, _ := g.MatchWithError(r)
	return matched
}

func (g *GeoCity) MatchWithError(r *http.Request) (bool, error) {
	if g.app == nil {
		return false, fmt.Errorf("geocity app not initialized")
	}
	if err := g.app.startup.wait(r.Context(), g.app.updates.ctx); err != nil {
		return false, err
	}

	host, raw := extractClientIP(r)
	if host == "" {
		return false, nil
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

	return matched, nil
}

// parseGeoCityAppCaddyfile parses the global geocity option.
//
//	{
//	    geocity {
//	        interval 24h
//	        timeout 5m
//	        ipv4_source <url_or_path>
//	        ipv6_source <url_or_path>
//	        cache ttl 5m size 10000
//	        # or: cache off (default)
//	    }
//	}
func parseGeoCityAppCaddyfile(d *caddyfile.Dispenser, existing any) (any, error) {
	if existing != nil {
		return nil, d.Err("duplicate geocity global option")
	}
	app := new(GeoCityApp)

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
			case "ipv4_source":
				if !d.AllArgs(&app.IPv4Source) || app.IPv4Source == "" {
					return nil, d.ArgErr()
				}
			case "ipv6_source":
				if !d.AllArgs(&app.IPv6Source) || app.IPv6Source == "" {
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
		Name:  "geocity",
		Value: caddyconfig.JSON(app, nil),
	}, nil
}
