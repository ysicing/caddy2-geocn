package geocn

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/oschwald/geoip2-golang/v2"
	"go.uber.org/zap"
)

func TestMatchersSurviveReload(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	off := false
	cn := &GeoCNApp{Source: fixturePath(t, "Country.mmdb"), EnableCache: &off}
	city := &GeoCityApp{IPv4Source: fixturePath(t, "ip2region_v4.xdb"), IPv6Source: fixturePath(t, "ip2region_v6.xdb"), EnableCache: &off}
	provisionApp(t, cn)
	provisionApp(t, city)
	if err := cn.Start(); err != nil {
		t.Fatal(err)
	}
	if err := city.Start(); err != nil {
		t.Fatal(err)
	}
	m := &GeoCN{app: cn, logger: zap.NewNop()}
	g := &GeoCity{app: city, logger: zap.NewNop(), allKeywords: [][]string{{"中国"}}}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "114.114.114.114:443"
	if !m.Match(req) || !g.Match(req) {
		t.Fatal("expected match before reload")
	}
	if err := cn.Cleanup(); err != nil {
		t.Fatal(err)
	}
	if err := city.Cleanup(); err != nil {
		t.Fatal(err)
	}
	if !m.Match(req) || !g.Match(req) {
		t.Error("cleanup changed an in-flight match")
	}
}

func TestLegacyCacheAfterMigration(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	dir := filepath.Join(caddy.AppDataDir(), "geocn")
	if err := os.MkdirAll(dir, 0750); err != nil {
		t.Fatal(err)
	}
	fixture := fixturePath(t, "Country.mmdb")
	copyTestFile(t, fixture, filepath.Join(dir, "Country.mmdb"))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/a" {
			http.ServeFile(w, r, fixture)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	first := &GeoCNApp{Source: server.URL + "/a"}
	provisionApp(t, first)
	if err := first.Start(); err != nil {
		t.Fatal(err)
	}
	second := &GeoCNApp{Source: server.URL + "/b"}
	provisionApp(t, second)
	if err := second.Start(); err == nil {
		t.Fatal("reused legacy database after successful migration")
	}
}

func TestRemoteVersions(t *testing.T) {
	for _, header := range []string{"ETag", "Last-Modified"} {
		t.Run(header, func(t *testing.T) {
			t.Setenv("XDG_DATA_HOME", t.TempDir())
			var changed atomic.Bool
			fixture := fixturePath(t, "Country.mmdb")
			body, err := os.ReadFile(filepath.Clean(fixture))
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				etag, modified := `"old"`, "Mon, 01 Jan 2024 00:00:00 GMT"
				if changed.Load() {
					etag, modified = `"new"`, "Tue, 02 Jan 2024 00:00:00 GMT"
				}
				w.Header().Set("Last-Modified", modified)
				if header == "ETag" {
					w.Header().Set("ETag", etag)
					w.Header().Set("Last-Modified", "Mon, 01 Jan 2024 00:00:00 GMT")
				}
				if r.Method == http.MethodGet {
					_, _ = w.Write(body)
				}
			}))
			defer server.Close()
			app := &GeoCNApp{Source: server.URL}
			provisionApp(t, app)
			if err := app.Start(); err != nil {
				t.Fatal(err)
			}
			if need, err := app.checkNeedUpdate(t.Context()); need || err != nil {
				t.Fatalf("unchanged: %v %v", need, err)
			}
			changed.Store(true)
			if need, err := app.checkNeedUpdate(t.Context()); !need || err != nil {
				t.Fatalf("changed: %v %v", need, err)
			}
			if err := app.tryUpdate(t.Context()); err != nil {
				t.Fatal(err)
			}
			if need, err := app.checkNeedUpdate(t.Context()); need || err != nil {
				t.Fatalf("updated version still marked stale: %v %v", need, err)
			}
		})
	}
}

func TestReloadWhileUpdating(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	body, err := os.ReadFile(fixturePath(t, "Country.mmdb"))
	if err != nil {
		t.Fatal(err)
	}
	updated := bytes.ReplaceAll(body, []byte("iso_codeBCN"), []byte("iso_codeBJP"))
	var downloads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Last-Modified", "Mon, 01 Jan 2024 00:00:00 GMT")
		if r.Method == http.MethodGet {
			if downloads.Add(1) == 1 {
				_, _ = w.Write(body)
			} else {
				_, _ = w.Write(updated)
			}
		}
	}))
	defer server.Close()
	old := &GeoCNApp{Source: server.URL}
	provisionApp(t, old)
	if err := old.Start(); err != nil {
		t.Fatal(err)
	}
	next := &GeoCNApp{Source: server.URL}
	provisionApp(t, next)
	if err := next.Start(); err != nil {
		t.Fatal(err)
	}
	const ip = "114.114.114.114"
	if got := next.lookupCountry(ip); got != "CN" {
		t.Fatalf("initial country %s", got)
	}
	if err := old.updateGeoFile(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := next.checkNeedUpdate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := next.lookupCountry(ip); got != "JP" || downloads.Load() != 2 {
		t.Fatalf("country %q, GETs %d", got, downloads.Load())
	}
}

func TestUpdateAfterFrequentReload(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	fixture := fixturePath(t, "Country.mmdb")
	checked := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			select {
			case checked <- struct{}{}:
			default:
			}
		}
		http.ServeFile(w, r, fixture)
	}))
	defer server.Close()
	const interval = 300 * time.Millisecond
	start := func() *GeoCNApp {
		app := &GeoCNApp{Source: server.URL, Interval: caddy.Duration(interval)}
		provisionApp(t, app)
		if err := app.Start(); err != nil {
			t.Fatal(err)
		}
		return app
	}
	app := start()
	for range 6 {
		select {
		case <-checked:
			return
		case <-time.After(interval / 3):
		}
		previous := app
		app = start()
		if err := previous.Stop(); err != nil {
			t.Fatal(err)
		}
	}
	t.Fatal("reload postponed all scheduled checks")
}

func TestReloadDuringSlowCheck(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	fixture := fixturePath(t, "Country.mmdb")
	started := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			started <- struct{}{}
			<-r.Context().Done()
			return
		}
		http.ServeFile(w, r, fixture)
	}))
	t.Cleanup(server.Close)
	old := &GeoCNApp{Source: server.URL, Interval: caddy.Duration(50 * time.Millisecond)}
	provisionApp(t, old)
	if err := old.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("update check never started")
	}
	next := &GeoCNApp{Source: server.URL}
	provisionApp(t, next)
	done := make(chan error, 1)
	go func() { done <- next.Start() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		if err := old.Stop(); err != nil {
			t.Error(err)
		}
		<-done
		t.Fatal("reload blocked on a remote check despite valid cache")
	}
}

func TestGeoCityIndependentUpdates(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	v4 := fixturePath(t, "ip2region_v4.xdb")
	v6 := fixturePath(t, "ip2region_v6.xdb")
	var waiting atomic.Bool
	checked := make(chan struct{}, 1)
	canceled := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v4" {
			if r.Method == http.MethodHead {
				waiting.Store(true)
				<-r.Context().Done()
				close(canceled)
				return
			}
			http.ServeFile(w, r, v4)
			return
		}
		if r.Method == http.MethodHead && waiting.Load() {
			select {
			case checked <- struct{}{}:
			default:
			}
		}
		http.ServeFile(w, r, v6)
	}))
	t.Cleanup(server.Close)
	app := &GeoCityApp{IPv4Source: server.URL + "/v4", IPv6Source: server.URL + "/v6", Interval: caddy.Duration(100 * time.Millisecond)}
	provisionApp(t, app)
	if err := app.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-checked:
	case <-time.After(5 * time.Second):
		t.Fatal("IPv6 check blocked by IPv4")
	}
	if err := app.Stop(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("IPv4 check survived shutdown")
	}
}

func TestIncompatibleMMDB(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	body, err := os.ReadFile(fixturePath(t, "Country.mmdb"))
	if err != nil {
		t.Fatal(err)
	}
	// 修改测试库的类型标记，模拟可打开但不支持 Country 的 MMDB。
	asn := bytes.Replace(body, []byte("database_typeNGeoIP2-Country"), []byte("database_typeLGeoLite2-ASN"), 1)
	var wrong atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if wrong.Load() {
			_, _ = w.Write(asn)
			return
		}
		_, _ = w.Write(body)
	}))
	defer server.Close()
	app := &GeoCNApp{Source: server.URL}
	provisionApp(t, app)
	if err := app.Start(); err != nil {
		t.Fatal(err)
	}
	wrong.Store(true)
	var invalidMethod geoip2.InvalidMethodError
	if err := app.updateGeoFile(t.Context()); !errors.As(err, &invalidMethod) {
		t.Fatalf("expected incompatible database type, got %v", err)
	}
	if got := app.lookupCountry("114.114.114.114"); got != "CN" {
		t.Errorf("country after failed update: %q", got)
	}
	disk, err := os.ReadFile(filepath.Clean(app.localFile))
	if err != nil || !bytes.Equal(body, disk) {
		t.Fatalf("valid cache replaced: %v", err)
	}
}

func TestReloadSharesDownload(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	body, err := os.ReadFile(fixturePath(t, "Country.mmdb"))
	if err != nil {
		t.Fatal(err)
	}
	updated := bytes.ReplaceAll(body, []byte("iso_codeBCN"), []byte("iso_codeBJP"))
	var gets atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	canceled := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("ETag", `"v2"`)
			return
		}
		switch gets.Add(1) {
		case 1:
			w.Header().Set("ETag", `"v1"`)
			_, _ = w.Write(body)
		case 2:
			close(started)
			select {
			case <-release:
				w.Header().Set("ETag", `"v2"`)
				_, _ = w.Write(updated)
			case <-r.Context().Done():
				close(canceled)
			}
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(server.Close)
	old := &GeoCNApp{Source: server.URL, Interval: caddy.Duration(50 * time.Millisecond)}
	provisionApp(t, old)
	if err := old.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("no update started")
	}
	next := &GeoCNApp{Source: server.URL}
	provisionApp(t, next)
	if err := next.Start(); err != nil {
		t.Fatal(err)
	}
	if got := next.lookupCountry("114.114.114.114"); got != "CN" {
		t.Fatal(got)
	}
	stopped := make(chan error, 1)
	go func() { stopped <- old.Stop() }()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		close(release)
		<-stopped
		t.Fatal("reload waited for slow download")
	}
	close(release)
	deadline := time.After(2 * time.Second)
	for next.lookupCountry("114.114.114.114") != "JP" {
		select {
		case <-canceled:
			t.Fatal("reload canceled shared download")
		case <-deadline:
			t.Fatal("reloaded app still has stale data")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if gets.Load() != 2 {
		t.Errorf("download count %d", gets.Load())
	}
}

func TestReloadSharesFailedCheck(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	heads := make(chan struct{}, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		heads <- struct{}{}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)
	path := databasePath(server.URL, "geocn", "Country.mmdb")
	if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil {
		t.Fatal(err)
	}
	copyTestFile(t, fixturePath(t, "Country.mmdb"), path)
	yesterday := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(path, yesterday, yesterday); err != nil {
		t.Fatal(err)
	}
	start := func() *GeoCNApp {
		app := &GeoCNApp{Source: server.URL}
		provisionApp(t, app)
		if err := app.Start(); err != nil {
			t.Fatal(err)
		}
		return app
	}
	old := start()
	select {
	case <-heads:
	case <-time.After(2 * time.Second):
		t.Fatal("missing overdue check")
	}
	start()
	if err := old.Stop(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-heads:
		t.Fatal("reload retried failed check immediately")
	case <-time.After(150 * time.Millisecond):
	}
}
