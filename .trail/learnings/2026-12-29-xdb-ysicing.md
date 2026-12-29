---
title: "校验 XDB 时兼容最后一个向量的文件末尾指针"
author: Ysicing
date: 2026-12-29
branch: master
id: l-6a128539
scope: repo
status: active
src: agent
touches:
  - AGENTS.md
  - README.md
  - common.go
  - geocity.go
  - geocn.go
  - geocn_test.go
---

## Decided
在加载阶段检查 XDB 索引边界，允许最后一个向量的结束指针恰好指向末条记录之后的文件末尾。

## Tried and ruled out
用所有向量的结束指针都不得超过末条记录起点这一条件扫描两份真实数据库时，IPv4 和 IPv6 都恰好误判了第 65535 个向量（从 0 开始计数）。仅尝试构建内存查询器也无法识别截断文件。

## Watch out
In the code:
geocity.go 的 validateXDB 需同时覆盖 IPv4 与 IPv6。检查新版本数据时要区分文件头的 EndIndexPtr 与向量的结束指针；两份样本的差值分别为 14 和 38 字节，恰好是各自的一条记录。
