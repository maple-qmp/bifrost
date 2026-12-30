# Bifrost Fork 长期维护手册

负责人：maple  
最后核对：2026-12-31（已建立 `dev-v2.10.0` 纯净移植分支，基线 `transports/v2.10.0`）

本仓库（`maple-qmp/bifrost`）是基于 `maximhq/bifrost` 的独立 fork，主要自定义能力是本地账号 Provider（`chatgpt`、`codebuddy`、`qwenwork`）与 macOS Homebrew 本地服务打包。

> **2026-12-31 轨道切换说明**：旧 `dev` 分支（`4f9e4c74d`）曾于 12-12 合入 `upstream/dev`（含 `framework/livestore` 新架构），无法与无 `livestore` 的 `v2.x` 正式版直接 `git merge`。因此本分支 `dev-v2.10.0` 是基于 **`transports/v2.10.0`**（`4b9108619`）另起的纯净移植分支：彻底回归 `v2.x` 正式版轨道，后续升 `transports/v2.10.x` / `v2.11.0` 时 `merge-base` 会精确落到上一个 release tag，不再出现跨架构冲突。

---

## 1. 上游跟踪策略

- **目标基线**：跟踪上游正式 Release Tag（`transports/v*` / `upstream/main`），**不再持续追 `upstream/dev`**。
  - 官方发布节奏见 `docs/release-cadence.mdx`：patch 2–3 天一次、minor 3–4 周一次，均累计包含历史修复。
  - 高危 CVE 或严重 Bug 在两次 minor 之间按需 `cherry-pick` 到 `dev`。
- **上游发版拓扑须知**：上游通过 squash-merge 将发版 PR（如 `e209861f90 V2.10.0 (#11750)`）合入 `main`，再 back-merge 回 `dev`。因此：
  - `git merge-base --is-ancestor <old-dev-mb> transports/v2.10.0` 会返回 `NO`，需同时比对发布日期与内容。
  - **首次**从历史 `upstream/dev` 基线切回 `transports/v2.x.y`（如 `transports/v2.10.0`）时，3-way merge-base 仍是 `c3a3d86ba`（2026-12-11），属于一次性基线对齐；完成之后，后续每次升 tag 的 merge-base 都会精确落到上一个 release tag，冲突面显著收敛。
- **合并方式**：固定使用「临时同步分支 + `--no-ff --no-commit` Merge + `git rerere`」，**不要对 `dev` 做 Rebase**。
  - 本地已开启：`rerere.enabled=true`、`rerere.autoupdate=true`。

---

## 2. 差异面与公共接入点清单

- **安全隔离区（0 上游重叠）**：
  - `core/providers/localaccount/`（含 `account.go`、`billing.go`、`codebuddy_risk.go`、`qwenwork_*.go`、`compat.go` 等）
  - `transports/bifrost-http/handlers/provideraccount.go` 及独立测试
  - `ui/app/workspace/providers/views/{providerAccount,qwenworkAccount*}.tsx`
  - `docs/openapi/paths/management/provideraccount.yaml`、`docs/providers/supported-providers/local-accounts.mdx`、`docs/fork-maintenance.md`
  - `scripts/homebrew/*`、`scripts/fork/*`
- **高频冲突与必须保留的接入点**：

| 层级 | 文件 | 同步策略 / 必须保留的挂钩 |
| --- | --- | --- |
| 生成物 | `docs/openapi/openapi.json`、`docs/openapi/openapi.yaml` | 禁止手解 JSON：保留上游 YAML + 我方新增引用后重跑 `cd docs/openapi && python3 bundle.py` |
| 依赖校验 | `core/go.sum`、`tests/cmd/*/go.sum` | 保留两边 `go.mod`（如 `wazero`），按对应模块目录分别执行 `go mod tidy`（禁止在根目录执行） |
| 核心生命周期 | `core/bifrost.go`、`core/schemas/bifrost.go`、`core/schemas/provider.go`、`core/schemas/mux.go` | 保留 `ChatGPT`/`CodeBuddy`/`QwenWork` 枚举及 `localaccount.Provider.Close()` 退休/移除清理 |
| 配置与迁移 | `framework/configstore/{clientconfig,migrations,rdb}.go`、`framework/configstore/tables/provider.go`、`transports/config.schema.json` | 保留 `LocalAccountConfig` 字段、`generateConfigHash` 哈希写入、`add_local_account_config_json_column` 迁移 |
| HTTP 传输层 | `transports/bifrost-http/server/{server,utils}.go`、`handlers/{providers,provider_keys}.go`、`lib/account.go` | 保留 `IsLocalAccountProvider` 无 Key 判定与 `localAccountEncryptCipher` 凭据加密挂载 |
| 前端注册 | `ui/lib/constants/{config,icons,logs}.ts*`、`ui/lib/types/{config,schemas}.ts`、`ui/lib/store/apis/providersApi.ts`、`ui/app/workspace/providers/views/{modelProviderConfig.tsx,utils.ts}` | 保留 3 个本地账号 Provider 映射、QW/CB 图标与 account API 端点 |
| 模型目录与定价 | `framework/modelcatalog/{modelinfo.go,datasheet/*}`、`core/providers/{openai,anthropic,gemini}/models.go` | 核对非定价能力回填未被覆盖；后续新增强制隔离到独立 helper 文件 |
| 仓规与文档 | `README.md`、`.gitignore`、`Makefile`、`tests/rawmaps/allowlist.txt`、`framework/livestore/registry/recordfields_test.go` | `allowlist.txt` 与 `recordfields_test.go` 保留最小条目；新 fork 说明统一写在本文件 |

后续演进原则：每次改动尽量把逻辑留在独立文件中，公共文件只留 1–3 行调用。可优先逐步抽离的三处热点：`lib/account.go`（→ `lib/localaccount_hook.go`）、`migrations.go`（→ `migrations_localaccount.go`）、`providersApi.ts`（→ `providerAccountApi.ts`）。

---

## 3. 日常巡检与同步 SOP

### 3.1 只读检查（随时可跑）

```bash
scripts/fork/check-upstream.sh --fetch
scripts/fork/check-upstream.sh --target transports/v2.10.0   # 指定目标 release tag
```

### 3.2 执行一次上游同步

1. **确认工作区干净并准备同步分支（会自动备份 `BifrostLocal`）**
   ```bash
   git switch dev && git pull --ff-only origin dev
   scripts/fork/prepare-sync.sh <目标 tag，如 transports/v2.10.0>
   ```
   - 应该看到：在 `~/Library/Application Support/BifrostLocal-backups/<时间戳>` 生成数据备份，并切到 `sync/upstream-...` 分支执行 `--no-ff --no-commit` merge。
   - 不对的话：若工作区有未提交改动脚本会拒绝执行，先提交再跑。

2. **按优先级处理冲突**
   - `docs/openapi/openapi.json`：解完 YAML 后重跑 `(cd docs/openapi && python3 bundle.py)`。
   - `go.sum`：在对应模块目录运行 `go mod tidy`（例如 `(cd core && go mod tidy)`）。
   - 核心/配置/传输/前端文件：对照第 2 节清单逐项核查我方挂钩未被吞掉。
   - 若上游包含 `v3.0.0` 等破坏性配置变更（如移除旧 routing rules / `tier_boundaries`），先对照 `docs/migration-guides/` 与 `scripts/bifrost-migration-cli` 核查本地 `BifrostLocal/config.json`。

3. **回归验收门禁（不触发真实计费请求）**
   ```bash
   go test -count=1 ./core/providers/localaccount ./core/schemas ./framework/configstore/... ./framework/modelcatalog/... ./transports/bifrost-http/handlers ./transports/bifrost-http/lib ./transports/bifrost-http/server
   go test -count=1 ./framework/livestore/registry -run 'TestRecordsHoldOnlyWhatTheirLoaderFills|TestEveryOtherRecordKindHoldsOnlyWhatItsLoaderFills'
   (cd ui && npm run typecheck && npm run lint && npx vitest run lib/constants/icons.test.ts)
   (cd tests/rawmaps && GOWORK=off go test -count=1 ./...)
   ```
   > 已知基线问题（2026-12-31 记录）：`tests/rawmaps` 存在 7 条既有未入 allowlist 项（含 `core/providers/localaccount: Provider.collectors`、`framework/logstore` 4 项、`transports/bifrost-http/integrations` 2 项）。同步时重点确认**没有新增**报错项。

4. **提交同步分支并本地重建部署**
   ```bash
   git commit -m "chore(sync): merge <目标 tag> into dev"
   git switch dev && git merge --no-ff <sync-branch>
   scripts/homebrew/install-local.sh
   brew test bifrost-local
   brew services restart bifrost-local
   curl -fsS http://127.0.0.1:8080/health
   ```
   - 应该看到：`/health` 返回 `{"components":{"db_pings":"ok"},"status":"ok"}`，且 `$(brew --prefix)/var/log/bifrost-local-error.log` 无迁移报错或 panic。
   - 人工抽查：打开 `http://127.0.0.1:8080` 确认 `chatgpt` / `codebuddy` / `qwenwork` 配置页与图标正常。

5. **回滚路径**
   - 代码未合回 `dev` 前：`git merge --abort && git switch dev && git branch -D <sync-branch>`。
   - 服务异常时：`brew services stop bifrost-local` → 从 `BifrostLocal-backups/<时间戳>` 还原数据（若新迁移改过数据库）→ 用上一版提交或 `<checkout>/tmp/homebrew/` 旧 formula 重装并 `brew services start bifrost-local`。

---

## 4. 已知分支与遗留项（2026-12-31）

| 项 | 状态 | 建议 |
| --- | --- | --- |
| `457be54b9`（CodeBuddy 风控/鉴权加固） | 已提交到 `dev`（对应 12-29 已部署的 `bifrost-local`） | 保持；按需推 `origin/dev` |
| `a35155df3`（QwenWork QW 图标） | 已提交到 `dev`，尚未重建部署 | 随下次 `install-local.sh` 一并生效 |
| `stash@{0}`（`WIP on dev: 916091cbc`） | 12-12 合并前的旧 WIP（`compat.go` 等 5 文件） | 人工 diff 核对是否已被覆盖后再清理 |
| `feat/doubaowork-provider`（`4605a8e40`） | 与 `origin` 同步，在研新供应商分支 | 保留；待 `dev` 完成上游同步后再合入/对齐 |
| `feat/ai-proxy-provider-migration`（`6a08413b0`） | 仅本地早期迁移分支（落后 `dev` 1,673 提交） | 核对无遗漏后打 `archive/*` tag 并删除 |

---

## 5. 执行记录

| 日期 | 操作人 | 基线 / 动作 | 结果 |
| --- | --- | --- | --- |
| 2026-12-12 | maple | 合并 `upstream/dev`（`f636ae65c` → `2e2743ee8`） | 完成（27 个冲突文件） |
| 2026-12-31 | 产品研发 | 拆分提交 CodeBuddy/QW 改动、开启 `rerere`、落地 `scripts/fork/` 与本手册、执行 `git fetch upstream --tags` 评估 | 完成（未合并、未重启、未删分支；发现 `transports/v2.10.0` 已于 12-28 发布，`upstream/dev` 落后 342 提交） |
| 2026-12-31 | 产品研发 | 从 `transports/v2.10.0` 新建纯净移植分支 `dev-v2.10.0`，迁入全部 `localaccount`/UI/脚本改动并适配回无 `livestore` 架构 | 完成并验证（`bifrost-http` 编译通过、备份 `config.db` 干跑健康检查 OK；未切现网服务、保留旧 `dev` 分支） |
