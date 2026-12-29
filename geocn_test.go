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
	"strings"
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
	if err := cacheLocalDatabase(dst, data); err != nil {
		t.Fatalf("copy file: %v", err)
	}
}

func newTestContext() caddy.Context {
	return caddy.Context{Context: context.Background()}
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
	files, err := os.ReadDir(filepath.Dir(cache))
	if err != nil || len(files) != 1 {
		t.Fatalf("expected only the database in cache directory, got %v, err=%v", files, err)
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
		ctx:        newTestContext(),
		lock:       new(sync.RWMutex),
		logger:     zap.NewNop(),
		httpClient: server.Client(),
	}
	defer app.Cleanup()
	checkCacheRecovery(t, fixture, app.localFile, app.loadDatabase, app.updateGeoFile)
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
				ctx:        newTestContext(),
				lock:       new(sync.RWMutex),
				logger:     zap.NewNop(),
				httpClient: server.Client(),
			}
			var searcher *xdb.Searcher
			load := func() error {
				return app.loadDatabase(server.URL, cache, version, &searcher)
			}
			update := func() error {
				return app.updateDatabase(server.URL, cache, version, &searcher)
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
		ctx:           newTestContext(),
		lock:          new(sync.RWMutex),
		logger:        zap.NewNop(),
		httpClient:    server.Client(),
	}
	defer app.Cleanup()
	app.tryUpdateSource(app.IPv4Source, cache, xdb.IPv4, &app.searcherIPv4)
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

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.ServeFile(w, r, fixture)
	}))
	defer srv.Close()

	app := &GeoCNApp{
		Timeout:   caddy.Duration(time.Second),
		Source:    srv.URL,
		localFile: localFile,
		ctx:       newTestContext(),
		lock:      &sync.RWMutex{},
		dbReader:  initialReader,
		logger:    zap.NewNop(),
		httpClient: &http.Client{
			Timeout: time.Second,
			Transport: &http.Transport{
				DisableKeepAlives: true,
				IdleConnTimeout:   time.Second,
			},
		},
	}

	if err := app.updateGeoFile(); err != nil {
		t.Fatalf("updateGeoFile failed: %v", err)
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

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.ServeFile(w, r, fixture)
	}))
	defer srv.Close()

	module := &GeoCityApp{
		Timeout:       caddy.Duration(time.Second),
		IPv4Source:    srv.URL,
		localIPv4File: localFile,
		ctx:           newTestContext(),
		lock:          &sync.RWMutex{},
		searcherIPv4:  initialSearcher,
		logger:        zap.NewNop(),
		httpClient: &http.Client{
			Timeout: time.Second,
			Transport: &http.Transport{
				DisableKeepAlives: true,
				IdleConnTimeout:   time.Second,
			},
		},
	}

	if err := module.updateDatabase(module.IPv4Source, module.localIPv4File, xdb.IPv4, &module.searcherIPv4); err != nil {
		t.Fatalf("updateDatabase failed: %v", err)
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
		{"OR match first", []string{"河北", "广东"}, "中国|0|河北省|石家庄市|联通", true},
		{"OR match second", []string{"广东", "联通"}, "中国|0|河北省|石家庄市|联通", true},
		{"OR no match", []string{"广东", "电信"}, "中国|0|河北省|石家庄市|联通", false},
		{"AND match", []string{"河北+联通"}, "中国|0|河北省|石家庄市|联通", true},
		{"AND partial no match", []string{"河北+电信"}, "中国|0|河北省|石家庄市|联通", false},
		{"AND all no match", []string{"广东+电信"}, "中国|0|河北省|石家庄市|联通", false},
		{"mixed AND+OR", []string{"广东+电信", "河北"}, "中国|0|河北省|石家庄市|联通", true},
		{"empty keywords match all", []string{}, "中国|0|河北省|石家庄市|联通", true},
		{"empty AND parts ignored", []string{"+河北++联通+"}, "中国|0|河北省|石家庄市|联通", true},
		{"only separators match all", []string{"++"}, "中国|0|河北省|石家庄市|联通", true},
		{"empty keyword matches all", []string{""}, "中国|0|河北省|石家庄市|联通", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := &GeoCity{}
			for _, keyword := range tt.keywords {
				g.allKeywords = append(g.allKeywords, strings.Split(keyword, "+"))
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

	_, err := downloadToTemp(ctx, client, tlsSrv.URL, target)
	if err == nil {
		t.Fatalf("expected TLS download to fail due to self-signed certificate")
	}
}
