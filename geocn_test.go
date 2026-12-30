package geocn

import (
	"bytes"
	"context"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/lionsoul2014/ip2region/binding/golang/xdb"
	geoip2 "github.com/oschwald/geoip2-golang/v2"
	"go.uber.org/zap"
)

func fixturePath(t *testing.T, name string) string {
	t.Helper()
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("unable to determine caller information")
	}
	return filepath.Join(filepath.Dir(filename), name)
}

func copyTestFile(t *testing.T, src, dst string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Clean(src))
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.OpenRoot(filepath.Dir(dst))
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	if err := dir.WriteFile(filepath.Base(dst), data, 0600); err != nil {
		t.Fatalf("copy file: %v", err)
	}
}

func checkCacheRecovery(t *testing.T, fixture, cache string, load, update func() error) {
	t.Helper()
	if err := os.WriteFile(cache, []byte("invalid database"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := load(); err == nil {
		t.Fatal("accepted an empty download during recovery")
	}
	if err := load(); err != nil {
		t.Fatalf("recover cache: %v", err)
	}
	if err := load(); err != nil {
		t.Fatalf("reuse cache: %v", err)
	}
	check, err := os.ReadFile(filepath.Clean(cache + ".json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := update(); err == nil {
		t.Fatal("accepted an invalid update")
	}
	want, err := os.ReadFile(filepath.Clean(fixture))
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Clean(cache))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("cache differs from the valid download")
	}
	after, err := os.ReadFile(filepath.Clean(cache + ".json"))
	if err != nil || !bytes.Equal(check, after) {
		t.Fatalf("check metadata changed after failed update: %v", err)
	}
	files, err := os.ReadDir(filepath.Dir(cache))
	if err != nil || len(files) != 2 {
		t.Fatalf("expected only the database and its check record in cache directory, got %v, err=%v", files, err)
	}
}

func newDatabaseServer(t *testing.T, fixture string) *httptest.Server {
	t.Helper()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 首次恢复返回空内容，第二次恢复成功，后续更新再次返回空内容。
		if requests.Add(1) == 2 {
			http.ServeFile(w, r, fixture)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(func() {
		server.Close()
		if got := requests.Load(); got != 3 {
			t.Errorf("expected two recovery attempts and one update request, got %d", got)
		}
	})
	return server
}

func TestGeoCNCacheRecovery(t *testing.T) {
	fixture := fixturePath(t, "Country.mmdb")
	server := newDatabaseServer(t, fixture)
	app := &GeoCNApp{
		Source:     server.URL,
		localFile:  filepath.Join(t.TempDir(), "Country.mmdb"),
		updates:    databaseUpdates{ctx: t.Context()},
		lock:       new(sync.RWMutex),
		logger:     zap.NewNop(),
		httpClient: server.Client(),
	}
	defer app.Cleanup()
	checkCacheRecovery(t, fixture, app.localFile, app.loadDatabase, func() error { return app.updateGeoFile(t.Context()) })
	if _, err := app.dbReader.Country(netip.MustParseAddr("1.1.1.1")); err != nil {
		t.Fatalf("reader after failed update: %v", err)
	}
}

func TestGeoCityCacheRecovery(t *testing.T) {
	for _, version := range []*xdb.Version{xdb.IPv4, xdb.IPv6} {
		t.Run(version.Name, func(t *testing.T) {
			filename, ip := "ip2region_v4.xdb", "1.1.1.1"
			if version == xdb.IPv6 {
				filename, ip = "ip2region_v6.xdb", "2400:3200::1"
			}
			fixture := fixturePath(t, filename)
			server := newDatabaseServer(t, fixture)
			cache := filepath.Join(t.TempDir(), filename)
			app := &GeoCityApp{
				updates:    databaseUpdates{ctx: t.Context()},
				lock:       new(sync.RWMutex),
				logger:     zap.NewNop(),
				httpClient: server.Client(),
			}
			var searcher *xdb.Searcher
			load := func() error {
				return app.loadDatabase(server.URL, cache, version, &searcher)
			}
			update := func() error {
				return app.updateDatabase(t.Context(), server.URL, cache, version, &searcher)
			}
			checkCacheRecovery(t, fixture, cache, load, update)
			defer searcher.Close()
			if _, err := searcher.Search(ip); err != nil {
				t.Fatalf("searcher after failed update: %v", err)
			}
		})
	}
}

func TestGeoCityRetryMissingSearcher(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "ipv4.xdb")
	if err := os.WriteFile(cache, nil, 0600); err != nil {
		t.Fatal(err)
	}
	fixture := fixturePath(t, "ip2region_v4.xdb")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, fixture)
	}))
	defer server.Close()
	app := &GeoCityApp{
		IPv4Source:    server.URL,
		localIPv4File: cache,
		updates:       databaseUpdates{ctx: t.Context()},
		lock:          new(sync.RWMutex),
		logger:        zap.NewNop(),
		httpClient:    server.Client(),
	}
	defer app.Cleanup()
	if err := app.updateDatabase(t.Context(), app.IPv4Source, cache, xdb.IPv4, &app.searcherIPv4); err != nil {
		t.Fatal(err)
	}
	if app.searcherIPv4 == nil {
		t.Fatal("a newer but corrupt cache prevented recovery")
	}
}

func TestRejectInvalidXDB(t *testing.T) {
	data, err := os.ReadFile(fixturePath(t, "ip2region_v4.xdb"))
	if err != nil {
		t.Fatal(err)
	}
	header, err := xdb.LoadHeaderFromBuff(data)
	if err != nil {
		t.Fatal(err)
	}
	reject := func(name string, version *xdb.Version, content []byte) {
		t.Helper()
		if err := validateXDB(version, content); err == nil {
			t.Errorf("accepted %s", name)
		}
	}
	reject("wrong IP version", xdb.IPv6, data)
	reject("truncated segment", xdb.IPv4, data[:len(data)-1])
	badVector := bytes.Clone(data)
	binary.LittleEndian.PutUint32(badVector[xdb.HeaderInfoLength:], ^uint32(0))
	reject("invalid vector pointer", xdb.IPv4, badVector)
	binary.LittleEndian.PutUint32(data[int(header.StartIndexPtr)+xdb.IPv4.SegmentIndexSize-4:], ^uint32(0))
	reject("invalid region pointer", xdb.IPv4, data)
}

func TestGeoCNAppUpdateGeoFileReplacesReader(t *testing.T) {
	fixture := fixturePath(t, "Country.mmdb")
	if _, err := os.Stat(fixture); err != nil {
		t.Fatalf("fixture missing: %v", err)
	}

	tmpDir := t.TempDir()
	localFile := filepath.Join(tmpDir, "Country.mmdb")
	copyTestFile(t, fixture, localFile)

	initialReader, err := geoip2.Open(localFile)
	if err != nil {
		t.Fatalf("open initial reader: %v", err)
	}

	body, err := os.ReadFile(filepath.Clean(fixture))
	if err != nil {
		t.Fatal(err)
	}
	updated := bytes.ReplaceAll(body, []byte("iso_codeBCN"), []byte("iso_codeBJP"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(updated)
	}))
	defer srv.Close()

	app := &GeoCNApp{
		Timeout:   caddy.Duration(time.Second),
		Source:    srv.URL,
		localFile: localFile,
		updates:   databaseUpdates{ctx: t.Context()},
		lock:      &sync.RWMutex{},
		dbReader:  initialReader,
		cache:     newIPCache(10, time.Hour),
		logger:    zap.NewNop(),
		httpClient: &http.Client{
			Timeout: time.Second,
			Transport: &http.Transport{
				DisableKeepAlives: true,
				IdleConnTimeout:   time.Second,
			},
		},
	}

	app.cache.Set("114.114.114.114", "")
	if err := app.updateGeoFile(t.Context()); err != nil {
		t.Fatalf("updateGeoFile failed: %v", err)
	}
	if got, err := app.lookupCountry("114.114.114.114"); err != nil || got != "JP" {
		t.Errorf("country after update: %q, %v", got, err)
	}

	if app.dbReader == nil {
		t.Fatal("expected dbReader to be set")
	}
	if app.dbReader == initialReader {
		t.Fatal("expected dbReader to be replaced")
	}

	if addr, err := netip.ParseAddr("1.1.1.1"); err != nil {
		t.Fatalf("parse ip: %v", err)
	} else if _, err := app.dbReader.Country(addr); err != nil {
		t.Fatalf("new reader lookup failed: %v", err)
	}

	var oldErr error
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("old reader call panicked: %v", r)
			}
		}()
		if addr, err := netip.ParseAddr("1.1.1.1"); err != nil {
			oldErr = err
		} else {
			_, oldErr = initialReader.Country(addr)
		}
	}()
	if oldErr == nil {
		t.Fatalf("expected old reader to report an error after update")
	}

	t.Cleanup(func() {
		if err := app.dbReader.Close(); err != nil {
			t.Error(err)
		}
	})
}

func TestGeoCityUpdateDatabaseReplacesSearcher(t *testing.T) {
	fixture := fixturePath(t, "ip2region_v4.xdb")
	if _, err := os.Stat(fixture); err != nil {
		t.Fatalf("fixture missing: %v", err)
	}

	tmpDir := t.TempDir()
	localFile := filepath.Join(tmpDir, "ip2region_v4.xdb")
	copyTestFile(t, fixture, localFile)

	initialSearcher, err := xdb.NewWithFileOnly(xdb.IPv4, localFile)
	if err != nil {
		t.Fatalf("open initial searcher: %v", err)
	}

	body, err := os.ReadFile(filepath.Clean(fixture))
	if err != nil {
		t.Fatal(err)
	}
	// 仅修改 XDB 头中的创建时间，文件长度保持相同。
	binary.LittleEndian.PutUint32(body[4:], binary.LittleEndian.Uint32(body[4:])+1)
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			http.ServeFile(w, r, fixture)
			return
		}
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	module := &GeoCityApp{
		Timeout:       caddy.Duration(time.Second),
		IPv4Source:    srv.URL,
		localIPv4File: localFile,
		updates:       databaseUpdates{ctx: t.Context()},
		lock:          &sync.RWMutex{},
		searcherIPv4:  initialSearcher,
		cache:         newCityCache(10, time.Hour),
		logger:        zap.NewNop(),
		httpClient: &http.Client{
			Timeout: time.Second,
			Transport: &http.Transport{
				DisableKeepAlives: true,
				IdleConnTimeout:   time.Second,
			},
		},
	}

	module.loadedIPv4, err = os.Stat(localFile)
	if err != nil {
		t.Fatal(err)
	}
	update := func() error {
		return module.updateDatabase(t.Context(), module.IPv4Source, localFile, xdb.IPv4, &module.searcherIPv4)
	}
	module.cache.Set("114.114.114.114", "")
	if err := update(); err != nil {
		t.Fatal(err)
	}
	if _, ok := module.cache.Get("114.114.114.114"); !ok || module.searcherIPv4 != initialSearcher {
		t.Fatal("identical update replaced the searcher or cleared its cache")
	}
	if err := update(); err != nil {
		t.Fatalf("updateDatabase failed: %v", err)
	}
	if got := module.lookupRegion("114.114.114.114"); got == "" {
		t.Error("stale empty region after update")
	}

	if module.searcherIPv4 == nil {
		t.Fatal("expected searcherIPv4 to be set")
	}
	if module.searcherIPv4 == initialSearcher {
		t.Fatal("expected searcherIPv4 to be replaced")
	}

	ip := netip.MustParseAddr("1.1.1.1").AsSlice()
	if _, err := module.searcherIPv4.Search(ip); err != nil {
		t.Fatalf("new searcher lookup failed: %v", err)
	}

	if _, err := initialSearcher.Search(ip); err == nil {
		t.Fatalf("expected old searcher to report an error after update")
	}

	t.Cleanup(func() {
		if module.searcherIPv4 != nil {
			module.searcherIPv4.Close()
		}
	})
}

func TestGeoCityMatchRegion(t *testing.T) {
	tests := []struct {
		name     string
		keywords []string
		region   string
		want     bool
	}{
		{"single keyword match", []string{"河北"}, "中国|0|河北省|石家庄市|联通", true},
		{"single keyword no match", []string{"广东"}, "中国|0|河北省|石家庄市|联通", false},
		{"country code", []string{"CN"}, "中国|河北省|石家庄市|联通|CN", true},
		{"country and provider", []string{"CN+联通"}, "中国|河北省|石家庄市|联通|CN", true},
		{"partial country code", []string{"C"}, "中国|河北省|石家庄市|联通|CN", false},
		{"legacy without country code", []string{"CN"}, "中国|0|河北省|石家庄市|联通", false},
		{"city in organization", []string{"北京"}, "中国|广东省|广州市|北京天为信通|CN", false},
		{"province in legacy organization", []string{"河北"}, "中国|0|北京市|北京市|河北海鲸科技", false},
		{"carrier abbreviation", []string{"河北+联通"}, "中国|河北省|石家庄市|中国联通|CN", true},
		{"full organization", []string{"广州+北京天为信通"}, "中国|广东省|广州市|北京天为信通|CN", true},
		{"OR match first", []string{"河北", "广东"}, "中国|0|河北省|石家庄市|联通", true},
		{"OR match second", []string{"广东", "联通"}, "中国|0|河北省|石家庄市|联通", true},
		{"OR no match", []string{"广东", "电信"}, "中国|0|河北省|石家庄市|联通", false},
		{"AND match", []string{"河北+联通"}, "中国|0|河北省|石家庄市|联通", true},
		{"AND partial no match", []string{"河北+电信"}, "中国|0|河北省|石家庄市|联通", false},
		{"AND all no match", []string{"广东+电信"}, "中国|0|河北省|石家庄市|联通", false},
		{"mixed AND+OR", []string{"广东+电信", "河北"}, "中国|0|河北省|石家庄市|联通", true},
		{"empty keywords", []string{}, "中国|0|河北省|石家庄市|联通", false},
		{"empty AND parts ignored", []string{"+河北++联通+"}, "中国|0|河北省|石家庄市|联通", true},
		{"only separators", []string{"++"}, "中国|0|河北省|石家庄市|联通", false},
		{"empty keyword", []string{""}, "中国|0|河北省|石家庄市|联通", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := &GeoCity{}
			for _, keyword := range tt.keywords {
				g.allKeywords = append(g.allKeywords, regionParts(keyword))
			}
			got := g.matchRegion(tt.region)
			if got != tt.want {
				t.Errorf("matchRegion(%q) = %v, want %v", tt.region, got, tt.want)
			}
		})
	}
}

func TestDownloadFileRejectsInvalidTLS(t *testing.T) {
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer tlsSrv.Close()

	tmpDir := t.TempDir()
	target := filepath.Join(tmpDir, "download.tmp")

	client := &http.Client{
		Timeout: 500 * time.Millisecond,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			IdleConnTimeout:   500 * time.Millisecond,
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	_, err := (databaseFile{path: target}).downloadToTemp(ctx, client, tlsSrv.URL)
	if err == nil {
		t.Fatalf("expected TLS download to fail due to self-signed certificate")
	}
}
