# Changelog

## v0.0.4
_发布日期：2027-01-01_

- docs: `Watch` 的 SSE 待办改为明确决策（保持 1s 轮询，理由与将来的替换点写清）。

- ci: workflow 改用 `go-version-file` 读取 go.mod 的 Go 版本，不再写死 1.23/1.25

## v0.0.3
_发布日期：2026-12-30_

- build: 依赖对齐到 go-storage v0.2.0 / go-storage-lock v0.3.8

## v0.0.2
_发布日期：2026-12-30_

- fix: 摘掉 Firebase 虚标的 CAS/ReliableTime 能力
- Initial commit: Firebase Realtime Database storage implementation

