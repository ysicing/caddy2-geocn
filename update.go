package geocn

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/caddyserver/caddy/v2"
	"go.uber.org/zap"
)

// 同一 URL 的新旧 App 可以同时存活。串行化写入，读取有效缓存无需等另一实例的网络请求。
var databaseLocks = caddy.NewUsagePool()

func withDatabaseLock(ctx context.Context, path string, fn func() error) error {
	value, _ := databaseLocks.LoadOrStore(path, make(chan struct{}, 1))
	defer databaseLocks.Delete(path)
	lock := value.(chan struct{})
	select {
	case lock <- struct{}{}:
		defer func() { <-lock }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return fn()
}

// 版本取自实际下载的响应。文件信息用于识别数据库与元数据分两次替换时留下的旧记录。
type remoteVersion struct {
	ETag         string
	LastModified string
	Checked      time.Time
	Modified     time.Time
	Size         int64
}

func responseVersion(h http.Header) remoteVersion {
	v := remoteVersion{ETag: h.Get("ETag")}
	if date, err := http.ParseTime(h.Get("Last-Modified")); err == nil {
		v.LastModified = date.UTC().Format(http.TimeFormat)
	}
	return v
}

func savedVersion(path string, info os.FileInfo) remoteVersion {
	var v remoteVersion
	data, err := os.ReadFile(filepath.Clean(path + ".json"))
	if err == nil && json.Unmarshal(data, &v) == nil && info.Size() == v.Size && info.ModTime().Equal(v.Modified) {
		return v
	}
	return remoteVersion{Checked: info.ModTime()}
}

func (v remoteVersion) save(path string, info os.FileInfo) error {
	v.Modified = info.ModTime()
	v.Size = info.Size()
	v.Checked = time.Now()
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	target := path + ".json"
	temp, err := writeTempFile(target, bytes.NewReader(data))
	if err != nil {
		return err
	}
	defer os.Remove(temp)
	return os.Rename(temp, target)
}

func sameDatabase(a, b os.FileInfo) bool {
	return a != nil && b != nil && os.SameFile(a, b) && a.ModTime().Equal(b.ModTime()) && a.Size() == b.Size()
}

// 首次迁移允许旧缓存兜底。一旦同一库已有按 URL 隔离的缓存，换源失败不能再退回无来源的旧库。
func allowLegacyCache(path, name string) bool {
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if prefix, ok := strings.CutSuffix(strings.TrimSuffix(entry.Name(), ".json"), "-"+name); ok && len(prefix) == 64 {
			return false
		}
	}
	return true
}

type databaseUpdates struct {
	ctx    context.Context
	cancel context.CancelFunc
	wg     *sync.WaitGroup
}

func (u *databaseUpdates) init(parent context.Context) {
	u.ctx, u.cancel = context.WithCancel(parent)
	u.wg = new(sync.WaitGroup)
}

// 重载时旧配置仍有在途请求。只停止后台任务，纯内存数据库随最后一个请求一起释放。
func (u *databaseUpdates) stop() {
	if u.cancel != nil {
		u.cancel()
		u.wg.Wait()
	}
}

// 同一路径的实例共享正在执行的检查和上一次尝试时间。只有成功检查才写入磁盘。
var updatePool = caddy.NewUsagePool()

type sharedUpdate struct {
	mu       sync.Mutex
	finished time.Time
	changed  chan struct{}
	cancel   context.CancelFunc
}

// Destruct 在最后一个观察者退出时执行。重载期间新实例已持有引用，下载可以继续。
func (s *sharedUpdate) Destruct() error {
	s.mu.Lock()
	cancel, done := s.cancel, s.changed
	s.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
	return nil
}

func (s *sharedUpdate) run(ctx context.Context, path string, check func(context.Context) error, logger *zap.Logger) {
	err := withDatabaseLock(ctx, path, func() error { return check(ctx) })
	if err != nil && ctx.Err() == nil {
		logger.Warn("database update failed", zap.String("file", path), zap.Error(err))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancel()
	s.cancel = nil
	s.finished = time.Now()
	close(s.changed)
	s.changed = make(chan struct{})
}

func (u *databaseUpdates) watch(file databaseFile, interval time.Duration, check func(context.Context) error, logger *zap.Logger) {
	// 必须在 Start 返回前持有引用，避免旧实例先退出并取消下载。
	value, _ := updatePool.LoadOrStore(file.path, &sharedUpdate{changed: make(chan struct{})})
	shared := value.(*sharedUpdate)
	last := time.Now()
	if info := *file.loaded; info != nil {
		if checked := savedVersion(file.path, info).Checked; checked.Before(last) {
			last = checked
		}
	}
	u.wg.Go(func() {
		defer updatePool.Delete(file.path)
		var seen time.Time
		for u.ctx.Err() == nil {
			shared.mu.Lock()
			if shared.finished.After(seen) {
				seen = shared.finished
				shared.mu.Unlock()
				if seen.After(last) {
					last = seen
				}
				// 其他实例可能刚刚完成下载，即使本实例的检查间隔更长也要立即换库。
				if _, err := file.sync(); err != nil && !os.IsNotExist(err) {
					logger.Warn("reload updated database", zap.String("file", file.path), zap.Error(err))
				}
				continue
			}
			changed := shared.changed
			var timer <-chan time.Time
			if shared.cancel == nil {
				if wait := time.Until(last.Add(interval)); wait > 0 {
					timer = time.After(wait)
				} else {
					ctx, cancel := context.WithCancel(context.Background())
					shared.cancel = cancel
					go shared.run(ctx, file.path, check, logger)
				}
			}
			shared.mu.Unlock()
			select {
			case <-u.ctx.Done():
				return
			case <-changed:
			case <-timer:
			}
		}
	})
}

func recordDownload(path string, version remoteVersion, loaded *os.FileInfo, logger *zap.Logger) {
	info, err := os.Stat(path)
	*loaded = info
	if err == nil {
		err = version.save(path, info)
	}
	if err != nil {
		logger.Warn("failed to save database version", zap.String("file", path), zap.Error(err))
	}
}

// 每个实例保留自己的内存库，只有写入和更新进度按缓存路径共享。
type databaseFile struct {
	path   string
	loaded *os.FileInfo
	load   func(string) error
}

// 先记录文件身份，避免读完旧数据后把并发替换的新文件标成已加载。
func (f databaseFile) sync() (bool, error) {
	info, err := os.Stat(f.path)
	if err != nil {
		return false, err
	}
	if sameDatabase(*f.loaded, info) {
		return false, nil
	}
	if err := f.load(f.path); err != nil {
		return false, err
	}
	*f.loaded = info
	return true, nil
}

func (f databaseFile) start(ctx context.Context, source, legacyName string, download func() error, logger *zap.Logger) error {
	_, err := f.sync()
	if err == nil || !isHTTPSource(source) {
		return err
	}
	updateErr := withDatabaseLock(ctx, f.path, func() error {
		// 等锁期间其他实例可能已经修好了缓存。
		if _, err := f.sync(); err == nil {
			return nil
		}
		return download()
	})
	if updateErr == nil || !os.IsNotExist(err) || !allowLegacyCache(f.path, legacyName) {
		return updateErr
	}
	if err := f.load(filepath.Join(filepath.Dir(f.path), legacyName)); err != nil {
		return updateErr
	}
	logger.Warn("using legacy database until download succeeds", zap.String("file", legacyName), zap.Error(updateErr))
	return nil
}

func (f databaseFile) needsUpdate(ctx context.Context, client *http.Client, source string) (bool, error) {
	// 单栈恢复也先尝试磁盘缓存。缺失或损坏时直接下载，忽略旧元数据。
	reloaded, err := f.sync()
	if err != nil {
		return true, nil
	}
	if reloaded {
		return false, nil
	}
	info := *f.loaded
	version := savedVersion(f.path, info)
	changed, err := checkRemoteUpdate(ctx, client, source, version)
	if err != nil || changed {
		return changed, err
	}
	if err := version.save(f.path, info); err != nil {
		return false, fmt.Errorf("save database check: %w", err)
	}
	return false, nil
}
