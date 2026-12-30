package geocn

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/lionsoul2014/ip2region/binding/golang/xdb"
	"go.uber.org/zap"
)

func TestRetryDelay(t *testing.T) {
	for _, tc := range []struct {
		failures       int
		interval, want time.Duration
	}{
		{0, 24 * time.Hour, time.Minute},
		{3, 24 * time.Hour, 8 * time.Minute},
		{1000, 24 * time.Hour, 24 * time.Hour},
		{0, time.Second, time.Second},
	} {
		if got := retryDelay(tc.failures, tc.interval); got != tc.want {
			t.Errorf("retryDelay(%d, %v) = %v, want %v", tc.failures, tc.interval, got, tc.want)
		}
	}
}

// 缺库时按退避间隔重试，恢复后回到正常的 interval。
func TestMissingDatabaseRetriesEarly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	synctest.Test(t, func(t *testing.T) {
		var loaded os.FileInfo
		file := databaseFile{path: path, loaded: &loaded, load: func(string) error { return nil }}
		began := time.Now()
		var attempts []time.Duration
		check := func(context.Context) error {
			attempts = append(attempts, time.Since(began))
			if len(attempts) < 3 {
				return errors.New("source unavailable")
			}
			if err := os.WriteFile(path, nil, 0600); err != nil {
				return err
			}
			return file.sync()
		}
		var updates databaseUpdates
		updates.init(t.Context())
		updates.watch(file, 24*time.Hour, check, zap.NewNop())
		time.Sleep(20 * time.Hour)
		updates.stop()
		if want := []time.Duration{time.Minute, 3 * time.Minute, 7 * time.Minute}; !slices.Equal(attempts, want) {
			t.Errorf("attempts at %v, want %v", attempts, want)
		}
	})
}

func TestReloadSkipsDownloadAfterConcurrentFailure(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	var gets atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if gets.Add(1) == 2 {
			close(started)
			<-release
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	v6 := fixturePath(t, "ip2region_v6.xdb")
	old := &GeoCityApp{IPv4Source: server.URL, IPv6Source: v6, Interval: caddy.Duration(500 * time.Millisecond)}
	provisionApp(t, old)
	if err := old.Start(); err != nil {
		t.Fatal(err)
	}
	<-started
	next := &GeoCityApp{IPv4Source: server.URL, IPv6Source: v6}
	provisionApp(t, next)
	done := make(chan error, 1)
	go func() { done <- next.Start() }()
	// 等新实例开始排队，再让旧实例的下载失败。
	path := databasePath(server.URL, "geocity", "ipv4.xdb")
	for {
		if refs, _ := databaseLocks.References(path); refs == 2 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := gets.Load(); got != 2 {
		t.Errorf("reload repeated a failed download: %d requests", got)
	}
}

func TestPruneInterruptedDownloads(t *testing.T) {
	dir := t.TempDir()
	current := filepath.Join(dir, strings.Repeat("a", 64)+"-Country.mmdb")
	old := time.Now().Add(-2 * time.Hour)
	files := map[string]bool{ // 值表示清理后是否保留
		current + ".download.1":                                             false,
		current + ".json.download.2":                                        false,
		current + ".download.active":                                        true,
		filepath.Join(dir, "Country.mmdb.download.user"):                    true,
		strings.TrimSuffix(current, "Country.mmdb") + "ipv4.xdb.download.3": true,
	}
	for path := range files {
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(path, ".active") {
			if err := os.Chtimes(path, old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := pruneDatabaseCaches(t.Context(), current); err != nil {
		t.Fatal(err)
	}
	for path, keep := range files {
		if _, err := os.Stat(path); (err == nil) != keep {
			t.Errorf("%s: keep=%v, stat err=%v", filepath.Base(path), keep, err)
		}
	}
}

func TestCacheDefaults(t *testing.T) {
	on := true
	for name, tc := range map[string]struct {
		app  GeoCityApp
		want bool
	}{
		"default":  {GeoCityApp{}, false},
		"ttl only": {GeoCityApp{CacheTTL: caddy.Duration(time.Minute)}, true},
		"explicit": {GeoCityApp{EnableCache: &on}, true},
	} {
		app := tc.app
		if err := app.Provision(caddy.Context{Context: t.Context()}); err != nil {
			t.Fatal(err)
		}
		if *app.EnableCache != tc.want || (tc.want && (app.CacheTTL == 0 || app.CacheMaxSize == 0)) {
			t.Errorf("%s: enabled=%v ttl=%v size=%d", name, *app.EnableCache, app.CacheTTL, app.CacheMaxSize)
		}
		_ = app.Cleanup()
	}
}

func TestEmptyXDBKeepsDatabase(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	for name, version := range map[string]*xdb.Version{"ip2region_v4.xdb": xdb.IPv4, "ip2region_v6.xdb": xdb.IPv6} {
		original, err := os.ReadFile(fixturePath(t, name))
		if err != nil {
			t.Fatal(err)
		}
		empty := bytes.Clone(original)
		clear(empty[xdb.HeaderInfoLength : xdb.HeaderInfoLength+xdb.VectorIndexRows*xdb.VectorIndexCols*xdb.VectorIndexSize])
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(empty)
		}))
		defer server.Close()
		path := filepath.Join(t.TempDir(), name)
		copyTestFile(t, fixturePath(t, name), path)
		app := &GeoCityApp{}
		provisionApp(t, app)
		var searcher *xdb.Searcher
		if err := app.updateDatabase(t.Context(), server.URL, path, version, &searcher); err == nil {
			t.Errorf("%s: empty index accepted", name)
		}
		if disk, err := os.ReadFile(filepath.Clean(path)); err != nil || !bytes.Equal(disk, original) {
			t.Errorf("%s: valid database replaced: %v", name, err)
		}
	}
}
