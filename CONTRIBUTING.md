# 贡献指南

感谢你考虑为 ProcMesh 贡献代码。本文档说明参与开发前需要了解的事项。

## 行为准则

参与本项目即表示你同意保持专业、尊重的沟通方式。技术分歧请针对代码和设计本身，不要针对个人。

## 报告问题

- **功能缺陷与改进建议**：使用 GitHub Issue，并尽量附上版本号（`procmesh --version`）、操作系统、复现步骤和预期行为。
- **安全问题**：**请勿公开提交 Issue**。请使用 GitHub 仓库的「Security → Report a vulnerability」私密报告通道，或直接联系维护者。在修复发布前请勿公开披露细节。

## 开发环境

| 依赖 | 版本要求 |
| --- | --- |
| Go | 1.25 或更高 |
| Node.js | 22.20.0 或更高的 22.x 版本 |
| GNU Make | 任意近期版本 |
| protoc + Go/TS 插件 | 仅在修改 `proto/` 下定义时需要 |

Linux 用于验证 systemd、cgroup、setuid 等完整生产语义；macOS 可用于日常开发和大部分功能验证。**Windows 不在支持范围内**，Agent 与 Shim 依赖 Unix 进程与文件系统 API。

## 构建与测试

```bash
# 构建全部三个二进制到 bin/
make web && make bin

# Go 测试（非 Agent 包与 Agent 测试分片并行执行）
make test

# 无缓存验收测试（真实进程与集群，耗时较长）
make test-acceptance

# 前端
cd web && npm ci
npm run dev          # 开发服务器
npm test             # 单元测试
npm run test:e2e     # Playwright E2E
npm run i18n:check   # 翻译完整性
```

提交前请确保本地至少通过：

```bash
gofmt -l . | grep -v node_modules   # 应无输出
go build ./...
go vet ./...
make test
```

## 代码约定

完整的架构约束与代码风格见 [`CLAUDE.md`](./CLAUDE.md)，其中「实施时禁止事项」一节列出了会破坏数据权威模型的改动方式，请务必先阅读。几条最关键的：

1. **不得**在非 Owner Agent 上修改进程权威数据
2. **不得**用 Gossip 传递配置变更（Gossip 只传摘要）
3. **不得**因为对端节点 FAILED 就在本机创建它的进程
4. 所有远程写操作**必须**携带 `operation_id`
5. 所有配置写操作**必须**携带 `expected_revision`

核心包（`process`/`shim`/`store`/`control`/`auth`）要求测试覆盖率不低于 80%，开发遵循 TDD：先写会失败的测试，再实现，最后重构。

## 提交信息规范

采用 [Conventional Commits](https://www.conventionalcommits.org/) 格式：

```
<type>: <描述>

<可选的正文>
```

`type` 取值：`feat`、`fix`、`refactor`、`docs`、`test`、`chore`、`perf`、`ci`。

## DCO 签署（必须）

本项目采用 [Developer Certificate of Origin](https://developercertificate.org/) 作为贡献来源声明。**所有提交必须包含 `Signed-off-by` 尾注**，否则 CI 会拒绝该 Pull Request。

DCO 是一份轻量声明，表示你有权提交这些代码并同意其以本项目的 [Apache-2.0 许可证](./LICENSE) 分发。它**不是**版权转让协议——你仍然保留自己贡献的版权。

### 如何签署

创建提交时加 `-s` / `--signoff` 参数：

```bash
git commit -s -m "fix(logmgr): 修复日志轮转导致输出丢失"
```

这会自动追加一行（使用你的 `user.name` 和 `user.email`）：

```
fix(logmgr): 修复日志轮转导致输出丢失

Signed-off-by: Your Name <you@example.com>
```

请确认 `git config user.name` 和 `git config user.email` 填写真实且正确的信息。

### 忘记签署时

- **单个提交**：

  ```bash
  git commit --amend -s --no-edit
  ```

- **分支上的多个提交**：

  ```bash
  # 对 base 分支之后的所有提交补签
  git rebase --signoff main
  # 或使用交互式 rebase，对需要补签的提交执行 --signoff
  ```

补签会重写提交哈希，因此需要 `git push --force-with-lease` 更新你的分支。

### 为什么需要 DCO

保留在必要时调整许可证或采用双授权的可能。许可证变更需要全体版权人同意——如果历史贡献未留下可追溯的来源声明，这项权利将永久丧失。

## Pull Request 流程

1. 从最新的 `main` 创建分支，分支名建议使用 `<type>/<简短描述>`，例如 `fix/log-rotation-loss`
2. 保持 PR 聚焦于单一改动，避免混入无关的格式化或重构
3. 确保 CI 全绿（Go 门禁 + 前端门禁 + DCO 检查）
4. 在 PR 描述中说明**动机**、**改动内容**和**验证方式**
5. 涉及 UI 的改动请附截图
6. 涉及 `proto/` 的改动请在 PR 中说明是否已运行 `make proto` 与 `make proto-ts`

新增或修改用户可见文本时，必须同步更新 `web/public/locales/` 下的中英文翻译，并通过 `npm run i18n:check`。

## 许可证

向本项目提交贡献即表示你同意其以 [Apache License 2.0](./LICENSE) 授权，并已按上述要求签署 DCO。
