# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [v1.8.4] - 2026-12-30

### Changed
- GeoCN 和 GeoCity 的查询缓存改为默认关闭，已显式配置缓存的站点不受影响
- GeoCity 默认下载超时由 30s 调整为 5m，IPv4 和 IPv6 数据库并行加载

### Fixed
- 修复数据库缓存损坏后无法恢复，以及热重载期间更新和查询不一致的问题
- HTTP 数据库按完整 URL 分开缓存，更新时按文件内容判断是否变化
- 地区规则不再因运营商或机构名称中含有地名而误命中
- 尚无可用数据库时从 1 分钟开始退避重试，不再等待完整的更新间隔
- 重载时若刚等到一次失败的下载，不再重复下载
- 清理中断下载残留的临时文件
- 拒绝索引为空的 XDB，避免覆盖可用的数据库
- 重复声明 `geocn` 或 `geocity` 全局配置时报错，不再静默覆盖前一段

### Added
- 数据库下载支持代理环境变量

## [v1.8.2] - 2026-10-09

### Fixed
- 修复 geocity 共享 xdb.Searcher 的 ioCount 并发写入，查询时复制轻量查询器并共享只读数据库缓冲
- 使用字节参数调用 ip2region Search，兼容原有依赖及新版 API，并复用已解析的 IP
- 缓存成功查询但数据库无数据的空结果，遵循现有容量和 TTL；查询错误不缓存

### Changed
- Debug 日志先判断是否输出，再构建字段，消除关闭 Debug 时的日志字段分配
- 地区规则在初始化时拆分，保留 OR 与 + 连接条件的 AND 匹配语义
- 优化纯 IP 提取，避免正常 ClientIP 走地址拆分的错误分配路径
- 升级 Go 版本要求至 1.26.0、Caddy 至 v2.11.7、geoip2-golang/v2 至 v2.4.0，并同步相关依赖和 GitHub Actions 版本

### Added
- 添加 IPv4/IPv6 并发查询、空结果缓存、IP 提取回归测试及完整 matcher 微基准

## [v1.8.1] - 2026-05-18

### Changed
- 简化 downloadFile 临时文件清理逻辑，移除双标志位模式，改用 defer 统一清理
- lookupRegion/lookupCountry 显式释放读锁，缩短锁持有时间，避免在 cache 写入期间持锁
- GeoCity.Provision 简化 allKeywords 初始化为直接 slice 赋值
- GeoCity.Match 简化为单行短路布尔表达式

## [v1.8.0] - 2026-05-18

### Added
- GeoCity regions 支持 AND 匹配：用 `+` 连接关键词表示同时包含（如 `"河北+联通"`），多个关键词之间仍为 OR 关系
- GeoCity matcher 添加 caddy.Validator 接口，要求至少配置一个 region 关键词

### Changed
- 移除 singleflight，mmdb/xdb 查询为纯内存操作，直接在 RLock 下查询性能更优
- 移除全局 downloadLocks map，各 App 下载已通过生命周期串行化
- 升级 caddy/v2 从 v2.11.1 到 v2.11.3
- 升级 go.uber.org/zap 从 v1.27.1 到 v1.28.0
- 升级 go.opentelemetry.io/otel 从 v1.40.0 到 v1.41.0

### Removed
- 移除已废弃的 `provinces` 和 `cities` 配置字段，统一使用 `regions`

### Fixed
- 修复 stale temp 文件导致数据库更新永久跳过的 bug
- 修复 Cache.Cleanup Phase 2 使用过期时间戳可能误删刚更新条目的问题
- 修复 copyFile 失败时未清理不完整目标文件的问题

## [v1.7.0] - 2026-02-25

### Changed
- 重构性能优化：O(1) 随机缓存淘汰策略，内存加载数据库避免文件句柄锁
- 统一 IP 类型为 netip.Addr，移除旧版 getIP/checkPrivateIP 实现
- 提取共享函数 extractClientIP、checkPrivateAddr、parseCacheBlock 到 common.go，消除代码重复
- GeoCity.Provision 预合并 allKeywords，消除每次请求的内存分配
- lookupRegion 改为接受 string 参数，避免 net.IP 堆分配
- downloadFile 使用 defer+closed flag 清理，统一 %w 错误包装
- 升级 caddy/v2 从 v2.10.2 到 v2.11.1
- 升级 nebula 从 v1.9.7 到 v1.10.3
- 升级 golang.org/x/sync 从 v0.18.0 到 v0.19.0

### Documentation
- 添加项目配置文件 CLAUDE.md 和 AGENTS.md
- 新增完整 Caddyfile 示例 (examples/Caddyfile)
- 更新缓存和 geocity 配置示例

## [2025-09-17]

### Added
- 网络超时控制功能，支持为所有 HTTP 操作设置超时时间
- 高性能 LRU 缓存实现，支持 TTL 过期和大小限制
- IPv4/IPv6 双栈支持，使用 ip2region 库的新版本
- 缓存功能默认启用，使用指针类型区分未设置和显式禁用
- 自动缓存目录管理，使用 Caddy 数据目录存储缓存文件
- 支持 HTTP URL 和本地文件路径作为数据源
- 热更新机制，远程数据源自动定期检查更新
- 全面的单元测试覆盖，包括缓存、更新和并发测试
- IP 版本检测辅助函数 (ipversion.go)
- 配置示例文件 examples/Caddyfile.cache
- Taskfile 任务：自动下载 mmdb 和 xdb 数据库文件

### Changed
- 简化配置结构，移除 LocalFile、LocalDir、IPVersion 等冗余字段
- GeoCN 模块统一使用 Source 字段替代 GeoFile 和 RemoteFile
- GeoCity 模块使用 IPv4Source 和 IPv6Source 分别配置双栈数据源
- 自动生成缓存路径，无需用户手动配置
- 更新所有配置示例以反映新的简化配置方式
- 改进并发安全性，使用 sync.RWMutex 保护共享资源
- 优化数据库更新流程，支持原子替换避免服务中断
- Dockerfile：分离 IPv4 和 IPv6 数据库文件复制
- Taskfile：添加数据库文件清理到 default 任务

### Fixed
- 修复并发访问缓存时的竞态条件
- 解决数据库更新时的内存泄漏问题
- 修复本地文件源的加载逻辑
- 改进错误处理和资源清理

### Documentation
- 更新 README.md 反映新的配置方式
- 添加详细的缓存配置示例和最佳实践
- 完善配置注释说明自动更新机制

## [2024-12-16]

### Changed
- 升级 Caddy 依赖从 v2.10.0 到 v2.10.2
- 升级 GitHub Actions checkout 从 v4 到 v5

## [2024-12-01]

### Added
- GeoCity 模块实现，支持城市级地理位置过滤 (#44)

### Documentation
- 修复文档中的拼写错误

## [2024-11-15]

### Security
- 升级 github.com/cloudflare/circl 修复安全漏洞
- 升级 github.com/go-jose/go-jose/v3 修复安全问题

### Changed
- 升级多个依赖包到最新版本
- 重构构建步骤和 GeoIP2 数据库集成
- 改进地理位置处理逻辑
