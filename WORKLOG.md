# samsh → samcommand 整合工作报告

日期：2026-12-10

## 目标

把 samsh 的执行引擎嵌进 samcommand，**替换其内部的 shell 调用**（不是替换系统
bash/powershell）。约束：所有代码改动必须走远程仓库，**绝不在生产服务器上改文件**
（会被覆盖）。

## 交付物

### 1. samsh 重构为可导入包 — v0.1.0 → v0.1.1

引擎从 `package main` 拆到 `samshcore/`，根包只保留 CLI/MCP 前端。

- 公开面刻意收窄（`api.go` 即全部契约）：`NewRunner(Options)`、`Runner.Run`、
  `RunWithTimeout`、`RunArgv`、`HasBuiltin`、`ClearCaches`、`Version`。
- Git 把 8 个文件识别为 rename，历史完整保留。
- 拆分过程中发现并修掉 2 个真实 bug：
  - `cmdMCP` 设置 `runner.Root` 却没同步 `CwdPath`，导致 `SAMSH_ROOT` 下工作目录
    落在围栏外，内置命令拒绝一切相对路径。
  - 前端直接读 page cache 私有字段 → 改为 `PageCache.Len()` / `ClearCaches()`。

验证：外部模块 import 实测成功（`outline` 就地执行，44 个内置命令，无子进程）。

### 2. samcommand 快速通道 — PR #29（已合并，`855d7e5`）

新增 `internal/samsh/samsh.go`，在 `RunShell` 的 `shellCommand()` **之前**插入一层
拦截；原逻辑一字未改（+21 行）。

**安全是设计核心**——一次错误的「已处理」会静默改变用户命令的语义。以下情况一律
拒绝拦截、回退原生路径：

| 条件 | 原因 |
|---|---|
| 流式（`LogTo`/`OnStart`）或后台任务 | 需要真实子进程 |
| 任何 env 覆盖 | PATH 与工具行为未被建模 |
| proot / Termux | 命令经 linker 或定制 system shell，引擎会绕过 |
| `&&` `\|\|` `;` `$(...)` 反引号 `>\|` 通配符 `$` 展开 | 引擎不实现 |
| cwd 在围栏外 | `DoCD` 会拒绝 |
| `SAMCOMMAND_NO_SAMSH=1` | 运维开关 |

### 3. CI 修复（samsh）

原 CI 连续 7 次失败，**根因是 macOS runner 从未真正执行任何步骤**（排队数分钟后
被 cancelled）。处理：

- 给 job 和测试步骤加 `timeout-minutes`，让卡死的 runner 快速失败而非静默占用。
- 把 macOS 移出测试矩阵：darwin/amd64、darwin/arm64 已由交叉编译矩阵覆盖，测试
  套件本身无 macOS 特有行为，Windows 路径处理仍由 windows-latest 覆盖。

结果：**9/9 全绿**，release 自动产出 6 个平台二进制 + SHA256SUMS。

## 实测数据

沙箱内（proot，文件系统有 syscall 拦截开销）：

| 路径 | 耗时 |
|---|---|
| 引擎进程内 | 10.3 ms/op |
| 单次子进程 | 14.5 ms/op |
| 节省 | 4.3 ms/op（1.4×） |

生产环境差距更大：原生路径还要付 bash 启动，Windows 上还有 Defender 逐进程检查。

**测量方法论说明（重要）**：本沙箱的 busybox 是残缺的，所有 applet 都报
`applet not found`，`bash -c ls` 直接 exit 127。所以基准测的是「fork 成本」这个
引擎真正消除的部分，而不是假装在做 shell-to-shell 对比。

## 验证

| 项目 | 结果 |
|---|---|
| `internal/samsh` 测试 | 10 个全过（命中/拒绝/特殊环境/开关/统计） |
| `internal/exec` 测试 | 全过（含既有用例） |
| `go build ./...` | 通过 |
| `go vet` / `gofmt` | 干净 |
| 干净克隆 main 复验 | 编译 + 两包测试全过 |
| samsh CI | 9/9 success |
| Release v0.1.1 | 6 个二进制，5.4–5.9 MB，真实体积 |

## 已知的既有失败（非本次引入）

`internal/server` 有 7 个失败：`TestRespencJobPollProtected`、`TestStaleKill_*`。
**已在未改动的原始代码上复现**，确认与本次改动无关，未处理。

## 遗留事项

1. **CI 里没有跑 `internal/server` 的失败**——这些是存量问题，建议单独修。
2. `install.ps1` 在工作区反复显示为已修改（CRLF 规范化噪声），已排除在提交外。
3. **凭据需要更换**：本次使用的 GitHub PAT 与生产服务器密码已在聊天记录中明文
   出现，建议轮换。
4. 生产构建：`wei.aitun.cc` 上按 `D:\samai_ci\readme` 执行拉取构建（本次未执行，
   遵守「不在服务器改代码」约束；仓库侧已就绪）。
