package geocn

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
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

// 文件信息用于识别数据库与检查记录分两次替换时留下的旧记录。
type databaseCheck struct {
	Checked  time.Time
	Modified time.Time
	Size     int64
}

func savedCheck(path string, info os.FileInfo) databaseCheck {
	var v databaseCheck
	data, err := os.ReadFile(filepath.Clean(path + ".json"))
	if err == nil && json.Unmarshal(data, &v) == nil && info.Size() == v.Size && info.ModTime().Equal(v.Modified) {
		return v
	}
	return databaseCheck{Checked: info.ModTime()}
}

func saveCheck(path string, info os.FileInfo) error {
	v := databaseCheck{Checked: time.Now(), Modified: info.ModTime(), Size: info.Size()}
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

// 签名 URL 轮换时，每种库保留使用中的来源和最近一份闲置缓存，方便回滚。
// 只清理带有配套检查记录的 URL 缓存，跳过旧版和用户自行放置的文件。
func pruneDatabaseCaches(ctx context.Context, current string) error {
	dir := filepath.Dir(current)
	inUse := func(path string) bool {
		_, active := updatePool.References(path)
		return active
	}
	_, name, _ := strings.Cut(filepath.Base(current), "-")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var idle []os.FileInfo
	for _, entry := range entries {
		// 进程被强杀时会留下下载中的文件。下载期间修改时间持续前进，超过一小时未变即可视为残留。
		if base, _, ok := strings.Cut(entry.Name(), ".download."); ok {
			hash, match := strings.CutSuffix(strings.TrimSuffix(base, ".json"), "-"+name)
			info, err := entry.Info()
			if match && len(hash) == 64 && err == nil && info.Mode().IsRegular() && time.Since(info.ModTime()) > time.Hour {
				if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil && !os.IsNotExist(err) {
					return err
				}
			}
			continue
		}
		hash, ok := strings.CutSuffix(entry.Name(), "-"+name)
		if !ok || len(hash) != 64 || !entry.Type().IsRegular() {
			continue
		}
		if _, err := hex.DecodeString(hash); err != nil {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if inUse(path) {
			continue
		}
		info, err := entry.Info()
		if err == nil && !savedCheck(path, info).Modified.IsZero() {
			idle = append(idle, info)
		}
	}
	slices.SortFunc(idle, func(a, b os.FileInfo) int {
		return b.ModTime().Compare(a.ModTime())
	})
	for i, info := range idle {
		if i == 0 {
			continue
		}
		path := filepath.Join(dir, info.Name())
		err := withDatabaseLock(ctx, path, func() error {
			if inUse(path) {
				return nil
			}
			if now, err := os.Stat(path); err != nil || !sameDatabase(info, now) {
				return nil
			}
			if err := os.Remove(path); err != nil {
				return err
			}
			return os.Remove(path + ".json")
		})
		if err != nil {
			return err
		}
	}
	return nil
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
	failed   time.Time // 在文件锁内记录，供等锁的启动流程判断是否刚失败过
	failures int       // 尚无可用数据库时的连续失败次数
	changed  chan struct{}
	cancel   context.CancelFunc
}

func acquireUpdate(path string) *sharedUpdate {
	value, _ := updatePool.LoadOrStore(path, &sharedUpdate{changed: make(chan struct{})})
	return value.(*sharedUpdate)
}

// 尚无可用数据库时尽快重试，并逐次加倍以免持续请求故障源。
func retryDelay(failures int, interval time.Duration) time.Duration {
	delay := time.Minute
	for range failures {
		if delay >= interval {
			break
		}
		delay *= 2
	}
	return min(delay, interval)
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

func (s *sharedUpdate) run(ctx context.Context, file databaseFile, check func(context.Context) error, logger *zap.Logger) {
	err := withDatabaseLock(ctx, file.path, func() error {
		err := check(ctx)
		if err != nil {
			s.mu.Lock()
			s.failed = time.Now()
			s.mu.Unlock()
		}
		return err
	})
	if err != nil && ctx.Err() == nil {
		logger.Warn("database update failed", zap.String("file", file.path), zap.Error(err))
	}
	// 先释放当前文件锁，再锁定闲置缓存。
	if *file.loaded != nil {
		file.prune(ctx, logger)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancel()
	s.cancel = nil
	if *file.loaded == nil {
		s.failures++
	} else {
		s.failures = 0
	}
	s.finished = time.Now()
	close(s.changed)
	s.changed = make(chan struct{})
}

func (u *databaseUpdates) watch(file databaseFile, interval time.Duration, check func(context.Context) error, logger *zap.Logger) {
	// 必须在 Start 返回前持有引用，避免旧实例先退出并取消下载。
	shared := acquireUpdate(file.path)
	last := time.Now()
	missing := *file.loaded == nil
	if info := *file.loaded; info != nil {
		file.prune(u.ctx, logger)
		if checked := savedCheck(file.path, info).Checked; checked.Before(last) {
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
				if err := file.sync(); err != nil && !os.IsNotExist(err) {
					logger.Warn("reload updated database", zap.String("file", file.path), zap.Error(err))
				}
				missing = *file.loaded == nil
				continue
			}
			changed := shared.changed
			var timer <-chan time.Time
			if shared.cancel == nil {
				delay := interval
				if missing {
					delay = retryDelay(shared.failures, interval)
				}
				if wait := time.Until(last.Add(delay)); wait > 0 {
					timer = time.After(wait)
				} else {
					ctx, cancel := context.WithCancel(context.Background())
					shared.cancel = cancel
					go shared.run(ctx, file, check, logger)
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

func recordDownload(path string, loaded *os.FileInfo, logger *zap.Logger) {
	info, err := os.Stat(path)
	*loaded = info
	if err == nil {
		err = saveCheck(path, info)
	}
	if err != nil {
		logger.Warn("failed to save database check", zap.String("file", path), zap.Error(err))
	}
}

// 每个实例保留自己的内存库，只有写入和更新进度按缓存路径共享。
type databaseFile struct {
	path   string
	loaded *os.FileInfo
	load   func(string) error
}

func (f databaseFile) prune(ctx context.Context, logger *zap.Logger) {
	if err := pruneDatabaseCaches(ctx, f.path); err != nil && ctx.Err() == nil {
		logger.Warn("failed to prune database caches", zap.Error(err))
	}
}

// 先记录文件身份，避免读完旧数据后把并发替换的新文件标成已加载。
func (f databaseFile) sync() error {
	info, err := os.Stat(f.path)
	if err != nil {
		return err
	}
	if sameDatabase(*f.loaded, info) {
		return nil
	}
	if err := f.load(f.path); err != nil {
		return err
	}
	*f.loaded = info
	return nil
}

func (f databaseFile) start(ctx context.Context, source, legacyName string, download func() error, logger *zap.Logger) error {
	err := f.sync()
	if err == nil || !isHTTPSource(source) {
		return err
	}
	shared := acquireUpdate(f.path)
	defer updatePool.Delete(f.path)
	began := time.Now()
	updateErr := withDatabaseLock(ctx, f.path, func() error {
		// 等锁期间其他实例可能已经修好了缓存。
		if err := f.sync(); err == nil {
			return nil
		}
		// 刚等完一次失败的下载，不再重复下载拖慢重载，交给后台重试。
		shared.mu.Lock()
		failed := shared.failed.After(began)
		shared.mu.Unlock()
		if failed {
			return errors.New("concurrent database download failed")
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
