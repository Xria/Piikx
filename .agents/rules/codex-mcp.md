---
trigger: always_on
---

# Piik 项目 Codex MCP 协作规则

- **职责分工**：Antigravity 负责需求拆解、关键边界把关、diff 验收、最终校验和本地提交；实质性的代码编写、重构与测试实现优先通过 `codex` MCP（`codex_run` / `codex_resume`）派发给 Codex 完成。
- **模型与推理强度**：调用 `codex` MCP 时默认传 `model: "gpt-6.2-sol"`；大模块实现或复杂跨端设计使用 `reasoning_effort: "xhigh"`，小修补、单测补充或局部调整优先使用 `high` 或 `medium` 以节省额度。
- **显式告知**：每次调用 Codex 智能体前，先输出一行简明中文说明本次交给 Codex 做什么。
- **复用 `thread_id`**：记录 `codex_run` 返回的 `thread_id`。同一任务或同一模块的后续修补、追改和补测优先调用 `codex_resume` 复用该 `thread_id`（提升缓存命中率、减少重复读文件）；仅在切换到无关任务或单会话上下文过长时新开 `codex_run`。
- **Worktree 沙盒参数**：本工作区是 linked worktree（`.git` 指向主仓库 `.git`）且 `go.exe` 位于用户目录，派发需要读写代码或运行 `git` / `go` / `npm` 的任务时传 `sandbox: "danger-full-access"`；纯只读分析使用 `read-only`。
- **交付边界**：派给 Codex 的任务要求只改代码和跑检查，不让 Codex 直接 `git commit` 或 `git push`；完成后由 Antigravity 复核 diff、确认验证通过并在当前私有分支创建本地提交。
