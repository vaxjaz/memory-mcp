# 首次正文与关联点增量交付：实施与验收

本节为 0.6.2 的历史验收，使用 integration protocol 6 和 schema 5。[安装指南](AGENT_INSTALL.md) 与 [升级包指南](AGENT_UPGRADE_PACKAGE.md) 以当前发布包为准。后续各节保留 0.6.1 和 0.6.0 验收快照。

## 0.6.2 的 ZCode 与 SQL 验收

Windows 原生 ZCode CLI 0.17.0 通过本机确定性模型和临时库验证。第一次 mysql_query 被暂停，memory_experience_lookup 的实际 PostToolUse 确认 1 条交付回执，重试后模拟 SQL 工具执行 1 次。用户另确认 0.6.2-dev.2 的 ZCode 回归通过。

[scripts/check_experience_trial.py](../scripts/check_experience_trial.py) 覆盖 12 项探针矩阵及扩展对照，包含 MCP 服务名、SQL 字段、Bash/Grep/Read、显式 business_signal、SELECT 边界和缺失 tool_response。缺结果路径释放绑定的技术挑战，正文交付计数为 0。schema-5 原库的只读副本检查通过，保留源表内容和已有投递记录。

已验证原生 ZCode 和历史快照中的 Codex 传输场景。Qoder CLI/IDE 仍为配置与协议回放覆盖。真实客户端场景使用合成模型响应来测传输，业务决策改善、误拦率和整体 token 成本仍缺少对照测量。

## 2026-11-18 独立复查与修复（0.6.1）

独立审查增加的三份回归文件均保留。基线四项失败已实际复现：观察落库后 B 的 CueText 丢失导致 silent；已交付 E1 直接命中掩盖未交付 E2；无 turn_id 的 input-a→input-b 复用旧观察；批量取消动作串到普通查询对象。旧版 A25 的单对象测试不足以证明批量和包装格式不会串单，本节补齐此覆盖，不把旧结论外推。

修复从当前仍有效的精确经验版本/cue 恢复固定文本；合并直接和观察候选并去重；以 native turn 或 event ID 哈希识别新输入与重复/晚到重放，只失效临时业务观察，保持正文/cue 账本和 context generation；输出按记录拆分，MCP JSON text 仅在本次事件解析，structuredContent 优先于文本副本。多对象混合自由文本不凭共现建立关系；同一 cue 的多个明确正向记录均保留。

全部 TestReview 回归、组合/反向用例及 Windows 编译测试通过。覆盖当前/旧输入事件重放、两种原生身份、完全无身份的保守失效、历史版本不借新 cue 释放、已有 schema-5 账本升级、两条正确记录保留而普通对象不误触发、6 种结果包装、私密字段排除、探测上限及原有 A→重复 A→B→重复 B。直接与观察同时命中同 cue 后重复 100 次追加为 0；已交付 E1 仍不能释放新 E2。

真实 Windows Codex 0.169.0-alpha.11.1 新增业务场景：先由 A 取得正文，批量来源返回 B 与普通对象，再执行普通对象查询、含已交付 A 入口的 B 对象查询及 B 重试。MCP [JSON text](validation/review-native-business-json.json) 与 [structuredContent](validation/review-native-business-structured.json) 两种包装均通过；后者还包含指向普通对象的冲突叙述副本，未用于推断。两次均实际 block 1、lookup/正文收据 1、A/B cue 记录共 2，普通对象新增 cue 0，B 的具体反例进入后续模型请求，B 重试新增记忆 0 字节；端到端分别 14.672 / 15.094 秒。这是临时库和本地确定性模型的原生传输验收，不是实际 OA 系统或自主语义质量验收。

真实原库只读副本已通过 [schema-5 增量升级与旧包恢复](validation/review-migration.json)：28 条 entries、14 条 profiles、全部源表逻辑哈希一致，副本迁移 327.5 ms；已有非零正文/cue 账本另以隔离回归验证保持不变。

此 0.6.1 快照尚未验证 ZCode/Qoder 的原生回执。缺少两类身份的重放识别以及无可靠输入绑定的旧工具结果晚到归属仍受限。未知格式/对象歧义保守不建立观察；可能降低覆盖。MCP isError 没有原生失败事件时的技术超时限制保持不变。下文数字是 0.6.0 首次验收快照，最终安装产物结果另见 DELIVERY_INSTALLATION.json。

## 已实现

稳定 cue 与入口别名索引、独立模型可见正文 DTO、按接收方/上下文/经验版本的正文与 cue 账本、原生 Pre 绑定调用和 Post 成功收据、完整分页逐页确认、原子正文/cue/索引更新、修订与旧数据兼容。主动 lookup/read 不受去重约束。Agent 可判断不适用、已修复或没有问题并继续，不要求登记、调查或改代码。

SessionStart 只给简短职责说明，不注入全库。正常输入不重置正文/cue；明确 compact/clear 后延迟到相关命中才查询。无时间/次数提醒、全轮通行证、原文采集、额外模型、异步经验写入或 Stop gate。新增风险进入新内容版本及首次正文，不能藏在短引用里。

## 真实原生传递与统计

证据：[合成原生统计](validation/native-delivery.json)，脚本 scripts/check_native_delivery.py。真实 Windows Codex CLI/app-server 0.169.0-alpha.11.1，桌面包 26.1111.2228.0。临时 CODEX_HOME、临时经验库、只读 fixture MCP 仅能读两份合成文件；模型端是本地确定性 Responses HTTP 服务，没有调用第二个模型。仅检查合成请求并保存聚合数据；未读取用户 transcript。

成功路径 A→lookup→重复 A→B→重复 B：实际 block 1、lookup 1、成功正文收据 1、触发 cue 1、增量 cue 发出 1、文件成功结果 3。首次 block 工具输出封装 479 字节；lookup 工具输出封装 1765 字节；重复 A 新增记忆 0；B 具体反例 developer context 封装 298 字节；重复 B 新增记忆 0。单次全过程 10.656 秒（含进程启动与本地模型往返）。累计记忆材料封装字节 0→479→2244→2244→2542→2542；这是 UTF-8 字节，不是 token。B 在实际下一次模型请求中可见，满足 A40；不是只在通知或日志中出现。

真实 app-server 继续输入及压缩实验：继续不新增 block；完成真实 contextCompaction 后 context generation 改变，未立即注入正文；下一次 A 命中重新查询，最后成功正文收据累计 2。全过程 13.375 秒。压缩模型仅返回合成摘要，不代替真实业务推理。测试只对 harness 自己创建的临时 hook 授信；真实用户 hook 信任配置未由测试改写。

错误实验：先生成真实 receipt，再由隔离代理改为 MCP isError。正文投递 0、cue 0，没有将生成当交付。此 Codex 版本不发送可用失败 Post 事件，因此不能即时故障放行；立即重试仍 block，最终以两分钟技术截止放行。数据库/适配器错误或有失败 Post 的路径会直接 fail-open。技术截止不记成功、不会安排补偿提醒。这是明确的宿主限制；不能声称所有失败即时放行。

Go 隔离链路连续 100 次 A 混用符号/文件/业务入口，新增记忆字节为 0；B 多入口合并为一个 cue，之后 100 次同样为 0。六个独立进程并发仅一个发送者；另一个真实子进程保留后退出，后续进程成功恢复。stdout 与 SQLite 无原子提交：写出后、提交前崩溃仍可能保守重放，不承诺端到端 exactly-once。

四适配器子进程重放（Linux）：无命中 hook 中位 11.1–13.4 ms、最大 14.6 ms。它不包含 Windows PowerShell 和真实模型耗时。此前同机 PowerShell 启动约 0.7–0.8 秒；窄 matcher 仍有必要。工具 schema、正文与追加上下文也有 token 成本；未测实际模型 token 增量或自主决策改善。

## 输出样例（仅合成 fixture）

首次 lookup 的 experience 正文形状如下；外层另有实际 root_id/id、receipt_id、分页和定位信息，均由系统生成：

```json
{"pitfall":"合成实验误以为备注变化自动影响日志","counterexample":"合成实验中业务备注已更新，日志仍读取独立旧参数。","impact":"合成日志可能保留旧文本","applicability":"同一合成回馈业务","boundary":"条件不同或已修复时可以直接继续，无需修改或登记拒绝","related_facts":["合成实验中备注更新后日志仍保留旧文本。","合成实验中日志生成读取独立旧参数，备注更新未传入。"],"evidence":[{"kind":"business","reference":"fixture:local-only","observation":"合成反例，不是真实事故"}]}
```

B 的单次短引用样例（身份前缀以占位符表示）：`E1@R1 · 取值入口：合成实验中日志生成读取独立旧参数，备注更新未传入。`。这不是修改指令，A/B 业务事实均不得写入真实经验库。

## A01–A43 对照

Linux 全量 Go 测试、go vet、14 项 Python 包装/发布单测、Windows TestDelivery 全部通过。

M = internal/memory/experience_delivery_test.go；H = internal/hooks/lookup_receipt_test.go；已有 experience/business/host_recall 测试一并回归。所有人为案例仅存在临时库。

| 项目 | 证据与结果 |
| --- | --- |
| A01–A08 | M 首次/重试/别名/新 cue/合并；真实 native success 验证 block、正文、短引用和静默 |
| A09–A10 | M E2 不继承 E1；首次仅消费触发 cue，不提前消费正文里的其他关联 |
| A11 | M 12 并发调用、6 独立进程，正常路径只有一个发送者 |
| A12–A13 | 生成后不登记；H isError/解析/传输错误；真实 isError 不误记；原生即时失败释放受限如上 |
| A14–A15 | M 篡改、跨身份、旧上下文不释放；相同成功回执幂等 |
| A16 | M ActualPageOnly：页1仅记一个；未返回版本仍 challenge；页2累计确认 |
| A17 | M challenge 候选强制纳入，查询词不匹配也不会悄悄消失 |
| A18 | M turn 变化不重置；真实 app-server 的 Continue 已验证 |
| A19 | M/H 显式 child identity 独立；真实 fork/subagent 生命周期未实测 |
| A20 | M compact 重放幂等；真实 contextCompaction 后延迟重查已验证；真实 clear 未实测 |
| A21 | M 别名、代码文件行移动/引用变更保持版本与历史证据；派生索引重建不清账本 |
| A22–A24 | M 实质修订旧收据不覆盖；主动 lookup；纯业务反例可写可查可触发 |
| A25 | 既有 business_test + check_host_recall.py：读后同对象观察，不能串单；真实 OA 客户端未实测 |
| A26 | M 同 cue 混用入口各 100 次，新增提示 0 字节 |
| A27–A28 | M 整句预算、剩余标记、未发不消费、超长/证据缺失拒绝；语义质量仍由宿主核实 |
| A29 | M stdout 失败释放、死 owner、真实进程退出恢复；保守重放窗口明确保留 |
| A30–A31 | H 精确服务名/原生别名、重复 setup、无 Stop/递归；真实 lookup Pre/Post 静默 |
| A32 | M 迁移/备份；真实原库只读副本 schema3→5 与旧版恢复，见下文 |
| A33 | 故障与技术超时的 fail-open 测试；原生无失败事件时立即重试仍可能阻挡，明确限制 |
| A34 | 单份 JSON text、无 structuredContent 双份；DTO 隐藏 cues/entrances；Post 不复制正文 |
| A35–A36 | M Pre 绑定旧上下文的晚到结果及并发普通 lookup 独立收据 |
| A37–A38 | 允许不适用/已修复判断的接口契约与不强迫后续行为已验证；自主模型判断质量未实测 |
| A39 | M 新 cue 事实进入实质新版本与首次正文，不能只发短线索 |
| A40 | 真实原生请求捕获：B 的具体反例进入模型继续请求 |
| A41–A42 | 无新匹配时静默；不采纳/没有新增事实不产生长期记录；不把任务拆解作为触发器 |
| A43 | M 边界修订保留旧版本；正文/cue/索引事务提交，故障回滚不退休旧正文 |

## 0.6.0 迁移与安装快照

原实际连接为 0.4.0-experience.1/schema3，Codex 配置同版；另有未启用的 0.5 包；ZCode 的 memory-review-trial 仍配置 0.3 并共享同一个 D: 库。安装必须一起更新共享入口；不以 0.5 源码覆盖原库。

[真实只读快照结果](validation/migration.json)：23 entries、9 profiles、19 links、2 bindings、1 experience_policy 及全部其他源表逻辑哈希完全一致；6 个 structured experience profiles 保留。重建17个可检索文档，旧 generated/cooldown 未提升为正文收据，正文投递0。Windows 副本迁移360 ms，integrity_check=ok。保留独立未升级副本并用原 0.4 二进制实际打开、核对源表哈希完成回滚验收。原库测试中只读，无合成业务写入。

生产安装的独立完整备份、配置与实际运行源码 SHA 以安装生成的 DELIVERY_INSTALLATION.json 为准；SOURCE_COMMIT/build-info 必须与本地和 GitHub 精确提交一致。安装需要重连宿主并审核新 hook，不能通过伪造真实信任哈希掩盖未启用。此报告不把独立 stdio bootstrap 冒充当前聊天的 MCP 热重载。

## 防退化复核及未验证范围

已对方案禁止项逐项复核：入口不是经验；cue 不扩张类依赖；无正文截断/标题代替事实；新风险不降级为短引用；无整轮豁免/冷却提醒/每任务提示；无 Agent 已读/拒绝/完成 API；无强迫采纳、改代码、补偿调查；无额外模型、原文日志、Stop 续轮。唯一流程是按经验版本、cue 与真实投递记录判断。收据不证明理解、适用性、调查完成或授权。追加上下文会累计，不能被当成覆盖槽。

0.6.0 快照未实测 ZCode/Qoder/Qoder IDE 的真实原生回执与模型可见注入、真实子 Agent/fork/clear、未报告的上下文裁剪、macOS/Linux 的真实 GUI 宿主。平台包交叉构建不是这些宿主验收。缺少 tool_use_id 的适配器只会 fail-open，不伪造成功。没有自然任务的自主模型使用样本，不能报告召回价值、误触发率、决策改善或模型 token 收益。

官方协议参考：[Codex hooks](https://learn.chatgpt.com/docs/hooks?site_variant=chatgpt&translationFallback=zh-Hans)。本机可执行文件的原生实测优先于网页对其他版本的描述。

## 0.6.3-dev.10 tool registration and cue matching

The Windows ZCode 3.16.3 isolated native fixture used a local mock model and a synthetic login MCP service. Login's Pre and Post had the same call ID. Write's native Pre carried file_path and content and had no context object. The cue used one expression combining a .sql suffix, case-insensitive UPDATE, a fix_third substring, and the observed login result. The first Write requested a lookup, the native lookup Post recorded delivery, and the retry wrote the fixture file. No real SQL or business service ran.

Executable replay verifies matching UPDATE and same-column SELECT, Write path and text from one registration, live field metadata, no state changes from doctor --probe, and result facts with wrong keys, stale results or expired TTL. The old dev.9 executable and a disposable schema 7 library verify migration to schema 8, cue behavior, original spelling, and restoring the backup with dev.9.

## 0.6.3-dev.11 cue prerequisites

Disposable Windows executable tests confirm that a cue with a Write and .sql prerequisite triggers on a matching body, allows a Grep call containing the same word, and does not match when only the filename contains the entrance. The read-only doctor reports prerequisite failure or an unknown path separately from a missed entrance. The same hook tests query prior results by their configured key, including wrong keys, stale results and expiry.

Migration from the actual dev.10 binary preserves schema 8 entries, existing match expressions and delivery history. A dev.10 binary rejects the resulting schema 9 library. The backup can be opened with dev.10.

## 0.6.3-dev.12 required experience write admission

The Windows executable's real MCP tool catalog lists admission as required for experience writes. Isolated stdio tests reject missing, null, blank and mismatched admission with an identical SQLite snapshot before and after each rejected call. New writes and previous_id revisions pass with a specific future judgment and an exact evidence reference. The extra text stays out of the stored body.

The actual dev.11 executable created a disposable schema 9 library and a request ID. Dev.12 opens it directly, reads the old entry unchanged, rejects the bare retry, and returns the original record for an admitted retry. These tests verify the server boundary. They do not measure how a live model classifies a correction.

## 0.6.3-dev.13 challenge retries and historical cursors

Two simultaneous Windows hook processes issuing matching test/dev tool calls now receive one forced lookup and share one challenge. Distinct candidate sets are still eligible for their own lookup. A challenge stays pending if the server generates a result without an observed Post receipt. Covered retries proceed across process restart and session resume, and the eventual receipt credits only the actual returned records. A partial result continues with the original challenge and cursor. Doctor reads one challenge by ID and exposes the current stage without changing SQLite.

The dev.12 Windows executable reproduced invalid next_cursor responses across short legacy IDs, old timestamp formatting and an empty timestamp. Dev.13 uses the original stored sort key for pagination. The executable reaches the last page for both empty and fixed-keyword queries, and the 33-record cleanup inventory returns all 33 distinct IDs. Ranked lookup paging and changed-filter rejection remain covered separately.

## 2026-11-20 两形态正文与前置热融合（0.6.4-dev.1）

依据 [EXPERIENCE_MODEL_GLM_HANDOFF.md](EXPERIENCE_MODEL_GLM_HANDOFF.md) §3/§4 实施，integration protocol 12、schema 10。基线为 v0.6.3（3394137）全量测试通过的 B 组行为快照。

**写入契约**。`memory_experience_record` 正文两形态互斥：`fact` 为一条有来源、带对象/环境/时间限定的业务事实；`counterexample` 为 pitfall+counterexample。`impact/applicability/boundary` 转为可选 legacy 限定字段，旧客户端五栏提交继续接受且逐字段保留，无任何字段被丢弃后返回成功。经验侧不再撰写 `cue.text`；约定工具（`memory_reference_record`）在 wire schema 与校验两层仍必填。互斥与缺形态错误带字段位置（`experience.fact` 等）。request_id 幂等与同内容去重对 legacy payload 保持字节级键兼容（`TestExperienceLegacyFiveFieldSubmissionStaysValid`、`TestExperienceFactFormWriteAndRecall`、`TestExperienceFormMutualExclusion`、`TestAgreementStillRequiresCueText`）。

**读取投影与短提醒**。lookup 投影新增 `form`，legacy 五栏与 cue.text 派生事实全量保留，不发布截短强断言。正文送达后新关联的一次短提醒从本版本正文派生（fact 全文或反例），限定完整；预算不足时退化为定位入口行而非截断（`TestCueReminderQuotesBodyFactWithQualifiers`、`TestCueReminderFallsBackToLocatorWhenBudgetExhausted`）。首个 lookup、投递去重、上下文重置等既有 A01–A43 行为随全量回归保持。

**旧库升级与回退（真实旧二进制）**。由 git tag v0.6.3 构建真正的 0.6.3 二进制，实际 setup+stdio 写入 legacy 五栏记录产出真实 schema 9 库，随后走完整链路：新二进制拒绝直接打开并提示 migrate；盘点报告把该记录同时列入 `current_entries_with_legacy_narrative_qualifiers` 与 `current_entries_with_cue_facts_beyond_body`；`migrate --apply --backup` 升级到 schema 10；升级库上 legacy 记录五栏与 related_facts 无损、fact 形态新写入与召回往返正常；回退基线可被真实 0.6.3 二进制打开并 lookup 出完整旧记录；升级后的库被 0.6.3 以 "database version 10 is newer than supported 9" 拒绝，不存在静默丢 `fact` 的降级读路径。机制层另有 `TestSchema10UpgradeFromSchema9KeepsDataAndBaseline`。

**stdio 实测**。`build/check-experience-forms-stdio.py` 以真实二进制在隔离库完成 initialize、七工具清单、bootstrap（protocol 12/schema 10/新特性位）、fact 写入、互斥诊断、legacy 五栏写入、去重与两形态召回；`scripts/smoke.py` 同步断言 protocol 12。

**真实 ZCode 原生宿主实测**。Windows 原生 ZCode 3.16.3（`D:\ZCode-Memory-Trial-3.16.3`）+ 本地确定性 mock 模型（无第二个真实模型），隔离配置与临时库，`build/check-zcode-native-forms.py` 交叉编译二进制一次会话内验证完整链路：含 `settlementCode` 的首次 Write 被挑战暂停（文件未落盘，challenge_id 进入模型请求）→ 宿主实际调用 `mcp__decision-memory__memory_experience_lookup` → PostToolUse 原生收据 `lookup_result_observed` 记账 → 重试 Write 放行写入 → 同记录第二 cue（`offlineSettlement`）的新关联未再次拦截，以 output 短提醒把 **fact 全文（含“各环境”“隔离夹具”限定）**送入第 5 次真实模型请求。落库证据：`experience_body_deliveries=1`（正文仅一次）、`cue_deliveries=[(settle, body_receipt), (envcfg, output)]`。这是传输与投递机制的真宿主验收；模型对该事实的判断质量（D/E 组能力增益）仍属盲测范围。

**未覆盖路径（如实标注）**。方案 §5 交接前挑战未启用，且已对本机宿主完成启用条件核对：ZCode 3.16.3 的 zcode.cjs（15.2 MB）事件面仅 `SessionStart/UserPromptSubmit/PreToolUse/PostToolUse/Stop`，`ops_asset_gate` 与任何 asset_gate 变体 0 次出现——该版本不存在"草稿已成型、可修改、未交接"事件，PostToolUse 只能事后回放；此路径记作未覆盖，不做投机接线。§6 D/E 组盲测与错误交付率对照需要预标注评分样本与真实 GLM 宿主（mock 模型只验证传输），为外部条件，本节不报告任何百分比。guide.md 已嵌入 §4 前置热融合常驻提示，其降低误用的效果未经能力盲测。Codex/Qoder 未做本次原生回归。

## 2026-11-20 外部审查修复（0.6.4-dev.2）

外部审查在隔离库复现了三个既有测试未覆盖的问题并指出两处宿主使用问题；五项均已修复并回归。

**P1 写边界（cue 文案与分离限定）**。`RecordExperience` 新增写边界校验（与读取/扫描校验分离，存量记录仍按宽容路径进入召回扫描）：经验侧提交 `cue.text` 被拒并给出字段位置（`experience.cues[i].text`），首次 lookup 不再把独立文案带进 related_facts，新关联短提醒不再优先投递指令式文案；fact 形态附带 `impact/applicability/boundary` 任一列被拒（`experience.*` 指示并入事实原句）。存量带文案记录经存储路径（Put）构造的回归验证：仍在召回扫描、正常匹配、正文投递后新关联按原文案投递（`TestLegacyStoredCueTextStillHonoredOnReadAndDelivery`、`TestExperienceWriteBoundaryRejectsAuthoredCueText`、`TestFactFormRejectsSeparateQualifierColumns`）。

**P1 短提醒断言边界**。新关联短提醒对 counterexample 形态追加存量限定（`（适用：…）（边界：…）`），不再把"仅测试环境观测"的事实发成无条件断言（`TestDeliveryA01…` 的 A06 断言与 `TestReviewObservedBusinessNewCueRetainsMaterial` 均验证限定随行）。

**P2 幂等重试先于校验**。`RecordExperience`/`RecordAgreement` 把已提交 request_id 的指纹比对移到一切校验之前：同 ID 同载荷直接返回原收据，同 ID 异载荷仍拒绝。真实跨版本复现（reviewer 场景）：真 0.6.3 二进制提交 2988 字节旧投影（带 request_id 与 cue 文案），迁移 schema 10 后新二进制原样重试返回原收据（新投影 3012 字节、带文案，重跑校验必拒）；同 ID 异载荷拒绝；无 request_id 原样新写入被拒并指向 `experience.cues[0].text`；存量记录读取无损（`TestCommittedRequestRetrySkipsTightenedValidation`）。

**P2 常驻 F 提示**。SessionStart 注入加入简短热融合提示（对照原始目标与作用对象、区别是否改变本步答案、当前证据支持/反驳/不足、证据不足且影响交付时核查或收窄）。真实 ZCode 会话（mock 模型全程未调 `memory_bootstrap`）验证提示经 SessionStart 进入第一次模型请求——直接按挑战调用 lookup 的宿主不再依赖 bootstrap 才能收到 F 提示。

**P2 预算回退入口**。短提醒超预算的回退行改为指名 `memory_read 读取 <版本ID>`（lookup 仅词项查询无法按 ID 取回）；回归断言回退行包含工具名与版本 ID，并实际按 ID 读取返回被省略的完整事实（`TestCueReminderFallsBackToMemoryReadLocator`）。

全量 Go 测试、smoke（0.6.4-dev.2）、stdio 两形态校验与真实 ZCode 宿主试验（含 F 提示断言）全部通过。上述仍为传输与协议行为验证；热融合判断质量与 D/E 盲测维持未覆盖。

## 2026-11-20 二轮外部审查修复（0.6.4-dev.3）

**P1 发布验收脚本**。发布流程实际调用的 `check_experience_trial.py --if-supported` 与 `check_host_recall.py` 此前仍在成功样本里提交 `cue.text`，在 dev.2 写边界下退出码 1。两份脚本的成功写入已去除文案，并各保留一个负例断言旧格式被拒且字段位置正确（`experience.cues[0].text`），`assert_rejected_unchanged` 同时验证拒绝不改库。内置 guide.md 的 cue 示例同步移除 `text` 字段。两脚本在 dev.3 二进制上实跑 PASS（四适配器 10–12 ms 无命中中位；MCP 写入/修订/多查询召回/分页/漂移与 admission 覆盖不变）。

**P1 存量 fact 短提醒限定**。dev.1 写入的 fact 记录可带分离 boundary（两版共用 schema 10）。`shortFact` 的 fact 分支改为与反例分支一致：追加存量 `applicability/boundary` 限定（新写入这些列为空，行为不变）；超预算仍回退 `memory_read` + 版本 ID。以 dev.1 存量形态（fact+boundary，经存储路径构造）回归：新关联提醒同时包含事实与“仅在测试环境验证”（`TestStoredFactReminderCarriesLegacyQualifiers`）。

**P2 别名修订继承历史文案**。`RecordExperience` 在指纹计算前按 `previous_id + cue ID` 继承未改动的存量文案：省略 `cue.text` 的纯别名修订恢复与原版本一致的内容键，走既有 alias 去重路径（版本 ID 不变、送达收据不断裂、RelatedFacts 不丢失）；新增或改写文案仍被写边界拒绝。真实二进制定测：0.6.3 建库（带文案）→ 迁移 → dev.3 省略文案加匹配入口 → 返回同版本 reused 且 `memory_read` 确认存量文案保留（`TestAliasRevisionInheritsStoredCueText`）。

**P2 重放快路径绑定检查**。`RecordExperience`/`RecordAgreement` 的已提交 request_id 快路径在返回历史收据前先执行当前项目/scope 绑定检查（目录改绑后重放返回绑定错误而非旧 scope 成功收据），正文校验仍被跳过；恢复绑定后同一重试重新成功（`TestReplayHonorsCurrentBinding`）。此前验证过的 2983 字节跨版本重试场景不受影响（绑定未变）。

dev.3 验证：全量 Go 测试、smoke、stdio 两形态校验、两个发布验收脚本、真实 0.6.3 别名继承定测与真实 ZCode 宿主试验全部通过。

## 2026-11-20 三轮外部审查修复（0.6.4-dev.4）

**P1 实质修订不再继承被推翻的文案**。自动继承限定为纯别名更新：`bodyIdentityKey`（去除 cue 文案与入口别名后的正文/限定/证据身份）与上一版一致才继承；正文或支持证据实质改变时不继承，新版本 related_facts 不再出现旧结论，短提醒取自新正文。定测（`TestMaterialRevisionStopsDeliveringSupersededText`）：OLD→NEW3 修正后首次 lookup 只含 NEW3，另一 cue 的新关联提醒引用 NEW3 且不含 OLD；纯别名修订保持上轮行为（同版本 reused、存量文案保留）。这正是"只改入口时保住历史事实；纠正事实时停止投递旧结论"的成对验收。

**P1 存量 cue.text 路径保限定**。`shortFact` 重构：存量文案、fact、反例三条路径统一经 `withStoredQualifiers`，且只拼接引句中缺失的限定（已含限定的完整文案不重复）。定测（`TestStoredCueTextReminderCarriersMissingQualifiers`）：dev.1 形态 fact+boundary+文案（"Code is STAGING." / "Only verified in TEST."）的提醒同时含事实与限定且限定只出现一次。

**P2 指纹回到原始载荷**。request_id 指纹改按客户端提交的原始载荷计算（继承只喂存储内容键），修复 dev.2 已提交修订在 dev.3 被误报 conflict。真实链路定测：真 0.6.3 写入基线（带文案）→ 迁移 → 真 dev.2 提交修订（previous_id+request_id、按边界提示省略文案）→ dev.4 原样重试**返回原收据**。

**P2 历史标签验收按目标版本选择断言**。cue 文案的负例断言以目标二进制版本判定（`smoke.rejects_cue_text`，≥0.6.4-dev.2 才断言拒绝），成功样本在旧边界目标上补回必填文案。两个发布脚本对真 0.6.3、真 dev.1、dev.4 三代二进制实跑全部 PASS。

**P2 宿主回归脚本**。`check_native_delivery.py` 与 `check_context_probes.py` 成功样本去除 cue 文案；native_delivery 的四处提醒断言改为正文派生文本（"取值入口：合成实验中业务备注已更新"）。context_probes 另有两处断言按 dev.13 起的单次请求语义更新（被 pending challenge 覆盖的命中放行，fact 门控经 doctor `outcome()==matched` 验证）。实跑：native_delivery 以真实 Windows Codex（rust exe）success 场景 `native_transport_pass=true`（block 1、正文收据 1、短提醒 1、重复命中新增 0 字节）；context_probes 本机 PASS。

dev.4 验证：全量 Go 测试、smoke、stdio 两形态校验、两个发布脚本 × 三代二进制、native_delivery（真实 Codex）、context_probes、真实 ZCode 宿主试验全部通过。

## 2026-11-20 审核交接包实施（0.6.4-dev.5 / dev.6）

依据外部审核交接包（`target/memory-mcp-review-26ef59e`，GLM-HANDOFF.md）分两批交付，`review_replay.py --check-repairs` 四项 A1–A4 与 `verify_write_contract.py` 五用例为验收合同。

**批次一（dev.5，提交 a1ff886）A1–A4**。
- A1/A2：首次 lookup 与短提醒共用同一条当前版事实路径——投影移除 cue 文案 related_facts，提醒只引本版正文（fact 全文；反例附存量限定，缺失才拼接）；被 dev.3 修订遗留的旧文案不再回流，正文内限定（"Only in TEST"）与旧 boundary 列两种存法在两次投递中都保留限定；存量 cue 文案保持身份，按 ID 可读并由迁移盘点列出。
- A3：已提交 request_id 分支在原始指纹不匹配时，只读重建 dev.3 的富化指纹（按请求自身 previous_id 补文案后重算）精确一致才放行原回执；改正文/换目标仍冲突，dev.2→新版、0.6.3→新版与失败未占 request_id 的既有路径回归通过。
- A4：distribute.yml 的包验收改为 `source/scripts/`（目标标签自带）执行 smoke/trial/host_recall，版本与校验和仍由 tooling 独立检查；trial/host_recall 按标签存在性执行。
- 证据：`review_replay.py --check-repairs --ref HEAD` 输出 PASS A1/A2/A3/A4（含 dev.1 写入→dev.3 修订→升级观察、dev.3 别名重试同回执、tag 工具链 smoke 退出码 0）。

**批次二（dev.6）W(x) 业务写入判断**。`memory_experience_record` 写入路径内嵌候选检索 C(x, scope)（证据定位精确关联、代码 path+symbol、入口值、正文词项≥3 并集，稳定排序限 3 条，只读零写入），首次命中返回 `needs_comparison`（候选当前事实+命中原因+比较 token，附标准判断提示词）；同草案同 request_id 附 `resolution.action` 二段提交：reuse 返回原 ID 并登记回执、supplement 在同 root 追加独立证据（正文与原证据不动，超 3 条上限要求显式 revise）、revise 走完整新版本、create 新建 root（target_id 仅为区分标记，绝不作 previous_id）、defer 零写入。候选集变化使 token 失效并返回最新候选；显式 previous_id 修订与精确内容复用不经比较。指纹对 resolution 与 admission 排除，原始草案响应丢失重试取回已提交结果。
- 机制验收：`verify_write_contract.py` 五用例（retry/reuse/create/supplement/defer）全 PASS——同义改写 reuse 后 1 root 1 版本、独立停用事实 create 后 2 root、独立台账补证后同 root 新版且双源俱在、defer 零写入、两阶段重放返回原结果。Go 侧另有精确复用绕行、跨 scope 隔离、token 过期返回新候选等回归（`write_comparison_test.go` 七项）。
- 手工对照矩阵（W5/W6 后半/W8/W9）与不预填动作的 GLM 盲测、公开漏检统计为后续外部条件，本节不报告判断准确率。

dev.6 验证：全量 Go 测试、smoke、stdio 两形态、host_recall/experience_trial/context_probes、verify_write_contract、真实 ZCode 宿主试验全部通过；批次一合同复验仍四绿。

## 2026-11-20 五轮审查修复（0.6.4-dev.7）

复审确认 A1–A4 关闭、W(x) 主流程通过后，对五个边缘场景收紧协议（复审脚本 `target/memory-mcp-review-862cc3b/recheck.py` 为验收合同，五场景全绿）。

**P1 目标越权**。reuse/supplement/revise 的 `target_id` 必须属于本次比较实际展示的候选集（token 已绑定该集合）且仍是当前版本；误传同项目其他记录的 ID 以 `comparison_target_not_shown` 拒绝，零写入。实测：结算比较只展示结算记录时提交仓库 ID，仓库记录保持 current，库内行数不变（`TestWriteComparisonRejectsOffListTarget`）。

**P1 并发重复建档**。候选复查移入 Put 写事务（Draft.preCommit 钩子，在去重/修订检查之后、落库之前执行；失败整体回滚不留半条记录）：普通 create 出现任一候选即中止为比较；已判定 create 仅在候选集与 token 一致时放行。实测双进程并发提交同义表述：一个 create、另一个 needs_comparison，库里 1 root（`TestWriteComparisonConcurrentParaphrasesSingleRoot`；recheck 并发场景同验）。

**P2 回执动作重放**。每次提交把实际动作与目标持久化到 `experience_request_outcomes`；重试返回原动作，同 ID 换动作或目标报冲突；历史请求（无 outcome 行）保持原行为。实测：reuse 提交后原样重试返回 `action=reuse` 同 ID，改报 create 被拒（`TestWriteComparisonReplaysCommittedAction`）。

**P2 无依据决策**。提交结果的 resolution 必须带非空最小差异（`resolution.difference`）且 `resolution.evidence_ref` 引用本草案证据；空差异与外来引用均拒绝（`TestWriteComparisonRejectsUnsubstantiatedResolutions`）。

**P2 候选分页**。候选响应保留完整排序表并按 `next_cursor`/`has_more` 分页（顶层 `cursor` 字段续读，最多 3 条/页）；修复了游标在指纹计算段被清空导致每页回到第一页的缺陷。实测 4 条共享快照与 cue 的记录：第 4 条经游标可达（`TestWriteComparisonPagingReachesHiddenCandidate`；recheck hidden_candidate `true_root_reachable=true`）。token 失效统一返回新 token 的 needs_comparison 页。

token 失效语义微调：不再有独立 `stale_comparison` 状态，改以新 token 返回最新候选（符合交接方案"返回新候选或明确的 stale 状态"二选一）。

dev.7 验证：全量 Go 测试、recheck 五场景、verify_write_contract 五用例、smoke、stdio、host_recall/experience_trial/context_probes、review_replay A1–A4 复验、真实 ZCode 宿主——全部通过。GLM 盲测（不预填动作的区分准确率）仍为外部条件。

## 2026-12-01 唤醒准入与复审（0.6.5）

`v0.6.5` 指向提交 `5d0266d`，由分发流程在 `main` 推送后自动发布（2026-12-01 01:32 UTC），不是草稿也不是预发布。它是 `v0.6.4`（提交 `4919e2d`，集成协议 12）之后的全部改动：一个文件里的工具规则、收窄后的写入比对、唤醒准入与复审、带源码树的构建标识。集成协议 14，库 schema 10；库格式不变，升级不需要停写入方。

**发布前（Windows，Go 1.26.11）。** `scripts/acceptance.py` 的 13 个关卡通过、0 失败、2 个跳过（Codex 原生传输、离线打包）。Go 测试六个包通过，Python 单元测试 18 项通过，场景 187 项、矩阵 76 项。另外从已提交的树不带 `--allow-dirty` 打了一次包：程序的 `build-info` 报提交 `5d0266d`、源码树与提交一致、`source_dirty` 为假，smoke 通过。

**分发流程（Linux，Go 1.27.3）。** 运行 46553695518 的每一步都成功：Python 单元测试、`go test`、`go vet`、打包、校验和、Linux 程序的 smoke、experience trial 和 host recall、发布资产。

**发布资产。** 8 个资产下载后逐个核对。校验和 7 个文件一致，`SHA256SUMS` 没有 CR 字节。Windows 包和 Linux 包里的程序 `build-info` 都报版本 `0.6.5`、提交 `5d0266d`、源码树与标签一致、`source_dirty` 为假；Linux 程序是在 WSL 里实际运行的。源码包 166 个文件与标签上的树相同。升级包 30 项，发布说明和安装指南的第一行都是 0.6.5。发布的 Windows 程序通过 smoke，内嵌指南与提交里的逐字节相同。

**本机安装。** 按发布包里 `UPGRADE_AGENT.md` 和 `AGENT_INSTALL.md` 的步骤，从测试版 `0.6.4-admission.8` 换到正式版 `0.6.5`。升级包放到本机后核对外层和内层校验和，程序的 `build-info` 与包里的 `SOURCE_COMMIT`、`SOURCE_TREE` 一致。用当时在运行的 `.8` 做一致性快照，备份整个数据目录（含 WAL）、客户端配置、钩子和服务入口，旧程序目录保留。新程序跑迁移预览，库格式 10 到 10；`tool-probes.json` 是现行格式。通过它的 MCP 接口再列一次三个范围共 33 条记录，与 11-26 逐条复核时相比没有增减和变化。对三个绑定项目各跑一次 `setup` 和 `doctor`：配置里 6 个事件的 10 条钩子和服务入口都指向 `0.6.5`，三个项目诊断一致，唤醒设置保留。`doctor --probe` 在 `vax-plan` 上回放一次命中和一次不命中。切换后新开的会话里 `SessionStart`、`UserPromptSubmit` 和 `PreToolUse` 钩子实际运行，客户端启动的两个服务进程都是 `0.6.5`。备份在 `UpgradeBackups\before-0.6.5-20261201`。

**没有验证的。** Linux arm64 和 macOS 两种包没有运行过。切换前就开着的会话仍用它们启动时装的钩子，要重开会话或重启客户端才全部换过来。主模型不追问就开复审窗口、宿主模型在复审里判得准不准、带归档记录的真实库上队列的变化，见能力矩阵第 13 节。

## 2026-12-01 复审窗口的绑定与续租修复（0.6.6）

`0.6.6` 在 `v0.6.5`（提交 `5d0266d`）之上只改一处：复审窗口的租约。集成协议 14、库 schema 10 都不变，没有迁移，上一版程序可以继续运行。改动在分支 `release/0.6.6-rc`，还没有提交、打包、发布，也没有装到本机；本机装的仍是 `0.6.5`。

**起因。** 团队成员在真实项目上把复审窗口开在 ZCode 的自主模式里：第一批交回，第二批核查超过 15 分钟，交回被拒，换码也被拒。根因在客户端运行时代码里核实：自主模式（`guarded`）对工具直接放行、不产生授权请求，`PermissionRequest` 钩子从不运行，窗口从未绑定到领取，读文件不续租。

**发布前（Windows，Go 1.26.11，未提交的工作区）。** `scripts/acceptance.py` 12 个关卡通过、0 失败、3 个跳过（Codex 原生传输和离线打包需要另外的输入，离线打包还要求已提交的树）。Go 测试六个包通过，Python 单元测试通过，场景 187 项、矩阵 76 项，能力矩阵 181 格自检一致，`smoke` 报版本 `0.6.6`。新增 Go 测试 8 个：memory 包 7 个、hooks 包 1 个。另外用真实的 `hook` 入口和 MCP 服务在隔离库里跑了一轮端到端 22 项：开场绑定、读文件续租、短码被指名、迟到提交被接受、没人领的领取被释放、同码续签回到原批次。这 22 项没有加进验收脚本。

**升级与回退演练。** 用 `UpgradeBackups\before-0.6.5-20261201\MemoryReviewData-copy` 这份静态副本做源（只读打开），一次性副本用 `0.6.6` 迁移：库格式 10 到 10，没有新增列，源库各表不变；用已装的 `0.6.5` 程序回退验证通过，42 条投递记录保留。

**没有验证的。** 真实 ZCode 自主模式窗口里的一轮：机制只有测试和隔离库端到端证明，要在团队成员的机器上装新版后复测。自主模式下授权钩子的拒绝不生效（Shell、写文件不会被拦），这次没有处理。离线打包、分发流程和发布资产核对，要等提交和发布之后。

## 2026-12-01 影子命中的日志与第二次复审的证据（0.6.6）

`0.6.6` 在复审窗口的租约之外再改一处：影子记录的第二次复审。集成协议 14、库 schema 10 都不变，没有迁移，没有新增存储。

**起因。** 使用者转来一份复审窗口的报告：影子记录转正做不成，说工具只给 `recall_hits`，不带命中落在哪些调用上。在本机库里只读核实：`review_claim` 一直回 `matches`（按工具和入口词的汇总），报告里那批记录不在本机库里，那个窗口实际收到了什么没法核对。读代码查出三处缺口：影子和已准入记录同一次调用命中时，影子被计数却从不入日志；回包没有把日志里已有的会话号交给复审；`procedure` 第 6 条把复审引向汇总表，还管它叫“调用”。日志按设计不存调用文本，会话里才有当时的任务。

**改动。** 影子命中另记一行日志，混合命中时也记。`review_claim` 的每条记录带 `sessions`（命中过的会话，最新的在前，最多 5 个）和 `changes`（第一次复审判它进影子时写的“会改变的动作”）。第 6 条改为先不看 `matches`，带着 `changes` 通读会话，写完结论再对照。

**验证（Windows，Go 1.26.11，未提交的工作区）。** `go vet ./...` 和 `go test ./...` 六个包通过，Python 单元测试 18 项通过；`scripts/acceptance.py` 12 个关卡通过、0 失败、3 个跳过（升级回退演练、Codex 原生传输、离线打包都需要另外的输入，离线打包还要求已提交的树）。新增 Go 测试 2 个：memory 包 `TestReviewItemNamesHitSessionsAndTheJudgment`（会话列表最新在前、上限 5、排除回放和别的记录；`changes` 按记录的根找到，不被后来的放行决定盖掉），hooks 包 `TestShadowHitSharesACallWithAnAdmittedRecord`（混合命中时两边各计一次、各记一行，影子不拦截）。`TestShadowRecordIsCountedAndLoggedButNeverDelivered` 和 `TestCueSamplesAreReplayedThroughTheToolRules` 各加一段断言。`scripts/check_scenarios.py` 用工作区构建的程序跑过：189 项通过、0 失败，复审一节新增 2 项（没命中过的记录不带会话；第二批带回命中过的会话和 `changes`）。能力矩阵 183 格自检一致。用 `package.py --allow-dirty` 打了测试包 `0.6.6-rc.1`（五个平台、升级包、源码包），校验文件逐个复算一致；Windows 包里的程序 `build-info` 报版本 `0.6.6-rc.1`、提交 `406ffc5`、`source_dirty` 为真，包里的文档与工作区逐字节相同。

**第二处：领取码抄错一位时的拒绝。** 使用者转来复审窗口的收尾：领取码只有 31 位，`review_submit` 和 `review_release` 都被拒，窗口判为死锁。核实领取码由 16 个随机字节的十六进制生成，`v0.6.2` 到工作区的每个版本都只会签出 32 位，本机库 10 条领取码全是 32 位；短的一位是窗口抄发时丢的。旧拒绝语里的“this one has 31 characters”指的就是它，被模型读成了项目里那条领取。现在拒绝语写明发来的码有几位、缺了一位或抄错了一位；本项目恰有一个领取码和发来的码只差一个字符时，三个复审动作都直接写出那个领取码；`review_release` 遇到本项目没签过的码也给同样的说明。`go vet ./...` 和 `go test ./...` 六个包通过，新增 `TestRefusalNamesTheClaimARetypedCodeIsOneCharacterFrom`（少一位、换一位、多一位都被指名，差两位的不认，别的项目看不到，拒绝之后原码照常领取）。这一处在测试包和本机安装之后才改，本机装的 `0.6.6-rc.1` 里还是旧的拒绝语。

**第三处：计数在、明细不在。** 随后那个窗口又报：一条影子记录有 5 次命中，`matches` 为空，转正确认不了。这是本节开头那个症状。计数器和日志是两回事：升级前旧缺陷记下的命中、随日志轮出的命中，都只有计数。回包原来不说明这一点，第 6 条还把 `sessions` 为空说成“还没有命中”。现在回包带 `hits_without_detail`（`recall_hits` 里在日志中没有明细的次数，按调用去重，不为负），第 6 条把“还没有命中”和“计数在、明细不在”分开，后者判 `unverified` 等新的命中。`TestReviewItemNamesHitSessionsAndTheJudgment` 加了断言：计 10 次、日志 7 次时为 3，计 2 次、日志 7 次时为 0；场景脚本第二批的检查加了 `hits_without_detail` 为 0。那台机器的程序是不是 `0.6.6-rc.1` 没有核实。

**第二处和第三处改完之后。** 重跑 `scripts/acceptance.py`：12 个关卡通过、0 失败、3 个跳过（同上），场景脚本 189 项通过、0 失败，矩阵 184 格自检一致。两处打进了测试包 `0.6.6-rc.2`（五个平台、升级包、源码包，`--allow-dirty`），校验文件逐个复算一致，包里的文档与工作区逐字节相同；还没有装到本机。

**没有验证的。** 真实复审窗口按新第 6 条读会话后判得准不准、会不会顺着入口词找关系，要在真实项目上看一轮；本机装的 `0.6.6-rc.1` 带着第一处改动，第二处和第三处在测试包 `0.6.6-rc.2` 里，还没有装。ZCode 的读会话视图只有任务和叙述，没有时间戳和工具调用，所以只判到会话一级：同一会话里既有需要的时刻又有无关提及时分不出来。通读比看汇总表慢，长会话读不完时按第 6 条判 `unverified`。
