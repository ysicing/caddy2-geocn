---
title: Caddy 重载后旧请求仍可能执行匹配
author: Ysicing
date: 2026-12-29
branch: master
id: l-325ace7a
scope: repo
status: active
src: agent
touches:
  - README.md
  - common.go
  - geocity.go
  - geocn.go
  - geocn_test.go
  - lookup_test.go
---

## Decided
停止旧实例的后台任务后，让在途请求继续引用纯内存数据库，最后由 Go 回收。有效缓存允许新实例直接读取，写入按路径串行。

## Tried and ruled out
在本地 Caddy v2.11.9 中让同一 HTTP 请求跨过强制重载，旧实例 Cleanup 清空查询器后，关闭查询缓存时第二次匹配从 true 变为 false。只验证新请求或已命中的缓存会漏掉这个时序。将启动读取与更新共用一把锁，还会让新配置等待旧实例的慢速 HEAD，而旧实例要等新配置启动后才停止。

## Watch out
In the code:
geocn.go 和 geocity.go 的数据库由 OpenBytes 和 NewWithBuffer 创建。若换回文件句柄或 mmap，需重新考虑旧请求的资源释放时机。update_test.go 的 TestMatchersSurviveReload 和 TestReloadDuringSlowCheck 覆盖这两个时序。
