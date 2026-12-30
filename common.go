package geocn

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
)

const (
	connectTimeout  = 10 * time.Second
	responseTimeout = 30 * time.Second
)

// getHost extracts the host part from an address string (may be IP or host:port).
func getHost(s string) string {
	s = strings.TrimSpace(s)
	// 纯 IPv4/主机名及未加方括号的 IPv6 不含端口，避免错误对象分配。
	if !strings.Contains(s, ":") || (strings.Count(s, ":") > 1 && !strings.HasPrefix(s, "[")) {
		return s
	}
	host, _, err := net.SplitHostPort(s)
	if err != nil {
		host = s
	}
	return strings.TrimSpace(host)
}

// isHTTPSource returns true if the source is an HTTP/HTTPS URL.
func isHTTPSource(source string) bool {
	return strings.HasPrefix(source, "http://") || strings.HasPrefix(source, "https://")
}

func validateSource(source string) error {
	if isHTTPSource(source) {
		u, err := url.Parse(source)
		if err != nil || u.Hostname() == "" {
			return fmt.Errorf("invalid HTTP database URL")
		}
		if port := u.Port(); port != "" {
			n, err := strconv.ParseUint(port, 10, 16)
			if err != nil || n == 0 {
				return fmt.Errorf("invalid HTTP database port %q", port)
			}
		}
		return nil
	}
	info, err := os.Stat(source)
	if err != nil {
		return fmt.Errorf("stat database: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("expected a regular database file: %s", source)
	}
	return nil
}

// 本地源每次启动直接读取。远端按完整 URL 隔离，避免换源或热重载时复用其他源的文件。
func databasePath(source, dir, name string) string {
	if !isHTTPSource(source) {
		return source
	}
	return filepath.Join(caddy.AppDataDir(), dir, fmt.Sprintf("%x-%s", sha256.Sum256([]byte(source)), name))
}

// Caddy 的 HTTP App 可能先启动。所有等待者通过关闭通道看到同一次启动的结果。
type databaseStartup struct {
	done chan struct{}
	err  error
}

func (s *databaseStartup) finish(err error) {
	s.err = err
	close(s.done)
}

func (s *databaseStartup) wait(ctx, app context.Context) error {
	select {
	case <-s.done:
		return s.err
	default:
	}
	select {
	case <-s.done:
		return s.err
	case <-ctx.Done():
		return ctx.Err()
	case <-app.Done():
		return app.Err()
	}
}

// 每次完整下载，按解压后的内容比较。返回空路径表示原库可继续使用。
func (f databaseFile) downloadToTemp(ctx context.Context, client *http.Client, remoteURL string) (string, error) {
	if err := os.MkdirAll(filepath.Dir(f.path), 0750); err != nil {
		return "", fmt.Errorf("create cache directory: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, remoteURL, nil)
	if err != nil {
		return "", fmt.Errorf("GET database: invalid URL")
	}
	resp, err := client.Do(req)
	if err != nil {
		// url.Error 包含完整的签名 URL，日志只保留底层错误。
		var requestErr *url.Error
		if errors.As(err, &requestErr) {
			err = requestErr.Err
		}
		return "", fmt.Errorf("GET database: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GET database returned HTTP %d", resp.StatusCode)
	}

	digest := sha256.New()
	path, err := writeTempFile(f.path, io.TeeReader(resp.Body, digest))
	if err != nil {
		return "", err
	}
	same, err := sameContent(f.path, digest.Sum(nil))
	if err == nil && !same {
		return path, nil
	}
	_ = os.Remove(path)
	if err != nil {
		return "", fmt.Errorf("compare cached database: %w", err)
	}
	// 磁盘缓存可能由另一实例恢复，确认当前实例也已加载成功再记录检查时间。
	if err := f.sync(); err != nil {
		return "", err
	}
	return "", saveCheck(f.path, *f.loaded)
}

func sameContent(path string, digest []byte) (bool, error) {
	file, err := os.Open(filepath.Clean(path))
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer file.Close()
	current := sha256.New()
	if _, err := io.Copy(current, file); err != nil {
		return false, err
	}
	return bytes.Equal(current.Sum(nil), digest), nil
}

func writeTempFile(localFile string, src io.Reader) (string, error) {
	dir := filepath.Dir(localFile)
	out, err := os.CreateTemp(dir, filepath.Base(localFile)+".download.*")
	if err != nil {
		return "", fmt.Errorf("creating temp file: %w", err)
	}
	tempFile := out.Name()
	if _, err = io.Copy(out, src); err == nil {
		err = out.Sync()
	}
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(tempFile)
		return "", fmt.Errorf("writing temporary database: %w", err)
	}
	return tempFile, nil
}

// newHTTPClient creates a new HTTP client with the given timeout.
func newHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			// 总超时要覆盖大文件传输。单独限制建连和等待响应头，避免失联的源长时间阻塞启动。
			DialContext:           (&net.Dialer{Timeout: connectTimeout}).DialContext,
			TLSHandshakeTimeout:   connectTimeout,
			ResponseHeaderTimeout: responseTimeout,
			ForceAttemptHTTP2:     true,
			DisableKeepAlives:     true,
		},
	}
}

// Generic cache implementation

// Cache is a generic TTL cache with random eviction.
type Cache[T any] struct {
	mu      sync.RWMutex
	entries map[string]*cacheEntry[T]
	maxSize int
	ttl     time.Duration
}

type cacheEntry[T any] struct {
	value     T
	timestamp time.Time
}

// 换库时持有应用写锁，确保旧查询已完成回填。
func (c *Cache[T]) clear() {
	c.mu.Lock()
	clear(c.entries)
	c.mu.Unlock()
}

// NewCache creates a new cache with the given max size and TTL.
func NewCache[T any](maxSize int, ttl time.Duration) *Cache[T] {
	return &Cache[T]{
		entries: make(map[string]*cacheEntry[T]),
		maxSize: maxSize,
		ttl:     ttl,
	}
}

// Get retrieves a value from the cache. Returns the value and whether it was found.
func (c *Cache[T]) Get(key string) (T, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	entry, exists := c.entries[key]
	if !exists || time.Since(entry.timestamp) > c.ttl {
		var zero T
		return zero, false
	}
	return entry.value, true
}

// Set stores a value in the cache.
func (c *Cache[T]) Set(key string, value T) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if _, exists := c.entries[key]; !exists && len(c.entries) >= c.maxSize {
		c.evictOne()
	}

	c.entries[key] = &cacheEntry[T]{
		value:     value,
		timestamp: time.Now(),
	}
}

// evictOne removes one random entry from the cache.
// For IP geo-lookup caches, precise LRU ordering is unnecessary;
// random eviction is O(1) and avoids the O(n) full-table scan.
func (c *Cache[T]) evictOne() {
	for key := range c.entries {
		delete(c.entries, key)
		return
	}
}

// Cleanup removes expired entries periodically until context is done.
// Uses two-phase cleanup to minimize lock contention.
func (c *Cache[T]) Cleanup(ctx context.Context) {
	ticker := time.NewTicker(1 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			// Phase 1: Collect expired keys with read lock
			c.mu.RLock()
			now := time.Now()
			var keysToDelete []string
			for key, entry := range c.entries {
				if now.Sub(entry.timestamp) > c.ttl {
					keysToDelete = append(keysToDelete, key)
				}
			}
			c.mu.RUnlock()

			// Phase 2: Delete expired entries with write lock
			if len(keysToDelete) > 0 {
				c.mu.Lock()
				now = time.Now()
				for _, key := range keysToDelete {
					// Re-check to avoid deleting entries updated between phases
					if entry, exists := c.entries[key]; exists && now.Sub(entry.timestamp) > c.ttl {
						delete(c.entries, key)
					}
				}
				c.mu.Unlock()
			}
		case <-ctx.Done():
			return
		}
	}
}

// checkPrivateAddr returns true if the address is private, loopback, multicast, or unspecified.
func checkPrivateAddr(addr netip.Addr) bool {
	return addr.IsLoopback() || addr.IsLinkLocalMulticast() || addr.IsLinkLocalUnicast() ||
		addr.IsPrivate() || addr.IsUnspecified() || addr.IsMulticast()
}

// extractClientIP extracts the client IP host and raw string from an HTTP request.
// It uses Caddy's ClientIPVarKey (which respects trusted_proxies) with RemoteAddr fallback.
func extractClientIP(r *http.Request) (host, raw string) {
	if clientIP, ok := caddyhttp.GetVar(r.Context(), caddyhttp.ClientIPVarKey).(string); ok && clientIP != "" {
		return getHost(clientIP), clientIP
	}
	return getHost(r.RemoteAddr), r.RemoteAddr
}

// 数据库已在内存中，查询缓存只在 IP 高度重复时略有收益，IP 分散时淘汰开销反而更高，因此默认关闭。
// JSON 中单独设置 TTL 或容量也视为启用，保持已有配置的效果。
func cacheEnabled(enable *bool, ttl *caddy.Duration, size *int) *bool {
	if enable == nil {
		on := *ttl != 0 || *size != 0
		enable = &on
	}
	if *enable {
		if *ttl == 0 {
			*ttl = caddy.Duration(5 * time.Minute)
		}
		if *size == 0 {
			*size = 10000
		}
	}
	return enable
}

func validateSettings(interval, timeout, ttl caddy.Duration, size int) error {
	switch {
	case interval <= 0:
		return fmt.Errorf("interval must be positive")
	case timeout <= 0:
		return fmt.Errorf("timeout must be positive")
	case ttl < 0:
		return fmt.Errorf("cache ttl must be positive")
	case size < 0:
		return fmt.Errorf("cache size must be positive")
	}
	return nil
}

func positiveDuration(value string) (caddy.Duration, error) {
	duration, err := caddy.ParseDuration(value)
	if err != nil {
		return 0, err
	}
	if duration <= 0 {
		return 0, fmt.Errorf("duration must be positive: %s", value)
	}
	return caddy.Duration(duration), nil
}

func parseDurationArg(d *caddyfile.Dispenser, target *caddy.Duration) error {
	var value string
	if !d.AllArgs(&value) {
		return d.ArgErr()
	}
	duration, err := positiveDuration(value)
	if err != nil {
		return d.Errf("%v", err)
	}
	*target = duration
	return nil
}

// parseCacheBlock parses the cache directive in a Caddyfile block.
// It handles "cache off" and "cache ttl <dur> size <n>" syntax.
func parseCacheBlock(d *caddyfile.Dispenser, enableCache **bool, cacheTTL *caddy.Duration, cacheMaxSize *int) error {
	args := d.RemainingArgs()
	if len(args) > 0 && args[0] == "off" {
		if len(args) != 1 {
			return d.ArgErr()
		}
		off := false
		*enableCache = &off
		return nil
	}
	on := true
	*enableCache = &on
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "ttl":
			i++
			if i >= len(args) {
				return d.Errf("missing value for cache ttl")
			}
			val, err := positiveDuration(args[i])
			if err != nil {
				return err
			}
			*cacheTTL = val
		case "size":
			i++
			if i >= len(args) {
				return d.Errf("missing value for cache size")
			}
			maxSize, err := strconv.Atoi(args[i])
			if err != nil || maxSize <= 0 {
				return d.Errf("invalid cache size: %s", args[i])
			}
			*cacheMaxSize = maxSize
		default:
			return d.Errf("unknown cache option: %s", args[i])
		}
	}
	return nil
}
