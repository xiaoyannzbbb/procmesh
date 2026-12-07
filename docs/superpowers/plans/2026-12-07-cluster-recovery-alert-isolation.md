# 网络分区恢复与告警隔离实现计划

**目标：** 修复线上失联后不能恢复、通知阻塞扫描及错误泄露凭据。
**规格：** `docs/superpowers/specs/2026-12-07-cluster-recovery-alert-isolation-design.md`
**执行：** 独立模块并行实现，主代理集成并验证；沿用当前用户工作区；实现验证完成后，用户明确授权提交。

## 任务

- [x] Gossip：`internal/cluster/` 实现自动恢复和生命周期测试；`internal/agentcfg/` 提供五秒默认 metadata 阈值配置；主代理接入 agent 并同步运维文档。
- [x] 脱敏：`internal/alert/channel.go` 与测试统一安全错误出口；`internal/api/alert.go` 保护历史错误输出。公共接口 `SanitizeDeliveryError(ch control.AlertChannel, err error) error`、`SanitizeDeliveryErrorText(text string) string`。
- [x] 发件箱：`internal/store/schema.sql`、`alert_delivery.go` 添加按通道持久化任务、事务写入和 generation 检查；`internal/alert/engine.go` 仅检测落库，新增独立通知 worker；先写慢发送、重启、退避、过期结果测试，再实现。
- [x] 集成：`internal/agent/run.go` 管理通知 worker 生命周期；更新已有测试以显式驱动通知投递，保留对去重、恢复、审计与失败结果的断言；同步设计和快速入门文档。
- [x] 验证：相关包测试、race、make test；独立审查并修复实质问题，记录验证限制。

## 审查重点

1. 分区恢复不恢复已撤销身份的权限，不影响本地业务进程。
2. 重复扫描不能延后或重置失败任务的重试；一个通道成功不能抑制另一通道失败。
3. 发送中告警恢复/再次触发时，旧任务结果不能覆盖新状态。
4. 通道禁用、任务重启、父 context 取消与 Store 关闭顺序安全。
5. 请求 URL 与历史错误都脱敏，errors.Is/As 和错误分类仍然有效。

## 实施与审查记录

- 各缺陷先用失败测试复现，再实现。通知任务以随机 generation 防止取消/重建后的旧结果误匹配；同状态更新只刷新 payload，不改变退避与重试次数。
- 独立审查发现并修复：排队任务使用批次旧通道配置；HTTP 服务异常退出时通知 worker 停止过晚；DNS seed 成功恢复后丢失原始主机名。前两项已关闭，DNS 已补真实 TCP/UDP 与可控 DNS 回归并通过。
- 相关告警/存储竞态测试通过；Gossip/配置与 API 新增路径竞态测试通过；go vet 与 diff --check 通过。
- make test-acceptance：157 个 agent 测试通过。首次并行全量验证有一项 P3 初始化超时；该用例单独连续 3 次通过，整套独立重跑通过，未放宽断言或超时。
- 最终 make test 全部通过（含 157 个 agent 测试）；告警/存储 race 168 项通过，Gossip/配置 race 104 项通过，API/通知新增脱敏及 SMTP 路径 race 23 项通过；受影响包 go vet、gofmt 与 git diff --check 通过。
- Web/Proto 未修改，Web E2E 不在本次验证范围。运行环境为 macOS，Linux 专属 systemd/cgroup/setuid 语义仍需在 Linux 验证。未部署。
