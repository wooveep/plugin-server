# ai-proxy 强类型 IR 架构分析与实施方案

| 字段 | 内容 |
| --- | --- |
| 状态 | P0–P5 实施与基准/Fuzz/离线 SDK 验证已完成，并完成 `modelfusion-dev`（Helm rev 28 / `ai-proxy 2.0.95`）P6 隔离路由批量验收（135/135 正向 + 5/5 负向，账务闭环）；`P03`（真机独立收件器 1/4/8 并发压测）、`E02`（集群内独立 HTTP 收件器）与 `T26` 10 分钟长跑留待发布窗口按需补跑，尚未推送远端或切流灰度 |
| 方案修订 | v4；2026-11-19 对齐 ai-proxy 2.0.94 (abc7a34a) 复审定稿 |
| 创建日期 | 2026-11-18 |
| 最近更新 | 2026-11-19 |
| 涉及项目 | plugin-server：ai-proxy、共享协议类型及客户端响应投影；部署验收由 modelfusion-deploy 承接 |
| 负责人 | 待确认 |
| 优先级 | 待确认 |
| 目标日期 | 待确认 |
| 需求来源 | 用户提供的 Responses → Chat → DashScope 开销分析；经四轮源码、官方协议、跨协议 Agent 兼容与平台合同审查定稿 |

## 决策与目标

采用 C：用强类型 Go 中间表示（IR）连接客户端协议与供应商协议，逐步替换跨协议路径中序列化的 Chat JSON/SSE 中转及安全投影二次解析。主要目标是集中维护协议语义、消除跨转换器的完整 JSON 编解码；性能与内存收益通过同条件对照确认。

请求、普通响应、流式事件分别建模。只把 `chatCompletionRequest` 换成另一个结构体，或者只开放一个返回结构体的方法，都不足以完成 C。现有 Chat 请求类型还含有 `any`、`interface{}`，并承载多种供应商内部字段（同时被 12 个非托管供应商文件引用），不能直接改名或删除作为规范 IR。

本次交付为经源码核查定稿的实施方案（v4）。下列阶段、接口、行为差异及文件拆分是已拍板的执行设计；开发、构建、部署和真实供应商验收均另有明确完成条件。

## 基线与工作边界

v2 初稿引用的历史工作树 `/home/cloudyi/.codex/worktrees/sp003-plugins-sp002/plugin-server`（`test-sp003`，初轮 `9f9edf9de8b80e66500db56d3284a5c8e7556383`、次轮 `2227c34474c804483081fc8ee533ec98141e1e9f`，`ai-proxy 2.0.90`）已在 SP004 切流时清理。经 Git 祖先链核实，`9f9edf9d`/`2227c344`、`local-reply.v1` 系列修复（`a2c30c4d`..`e646f4fa`）、`a2036de2`（`main` 及标签 `v2.2.1-sp004` 当前所指的 `ai-proxy 2.0.93`）以及最新跨协议 Agent 兼容提交均已线性合入干净的主检出 `plugin-server` `dev` 分支，当前统一开发与基线 B 对照快照重锚为 **`dev` @ `abc7a34a05f3cb9d1fc34d3e2c6a032696b48163`（`ai-proxy 2.0.94`）**。`dist/plugins/ai-proxy/2.0.94/`（`artifact_id=c953ce19-d5de-4fa0-ba07-e334135882bd`）已完成正式不可变制品登记并通过 `modelfusion-dev` Helm rev 25 真机 E2E 验收，故本方案后续实施候选版本须从 **`2.0.95+`** 起跳。

2026-11-18 编写 v2 时的旧 `dev`（`2112c633`，含未纳入正式发布的实验改动）已归档至 `bak-dev`（`2828f79c7444a45089d6135b83438012b13c772f`）。**严禁将 `bak-dev` 的源码合并或拣选回 `dev`**；仅两份 canonical-IR 设计与研究文档从 `2828f79c` 归位至当前工作区。

相对 v2 观察的 `2227c344`（`2.0.90`），当前基线 `abc7a34a`（`2.0.94`）新增了四个 `ai-proxy` 生产提交，实施时必须完整继承其合同并收口已核实的细部偏差：

1. `48cc0125`（`2.0.91`）：DashScope 支持 `thinking.type: "adaptive"`；`IncrementalOutput` 更新为 `streaming && (len(Tools) == 0 || (enableThinking != nil && *enableThinking))`；新增 `qwenPushedIncrementalToolCalls` 抑制增量模式下重复的 `id`/`function.name` 及空 `function:{}` 尾帧；Router 流式将 `r.supplier.publicUsage` 延迟至流完成且 `Usage.Status == "reported"` 时采信。
2. `aba25fdc`（`2.0.92`）：`prepareManagedExecution` 与 `managed_metering.go` 对最终出站字节检测 `hasManagedCacheControl` 以设置 `s.cacheMode`（`explicit`/`implicit`），并在终态计量写入 `cache_read_mode`、`cache_write_inapplicable` 与 `thinking_mode`。
3. `a2036de2`（`2.0.93`）：泛化多供应商 `thinking_mode`、`cache_mode`、多模态检索/向量 `visual_input`、百炼请求关联头证据（`x-request-id`/`x-dashscope-request-id`/`request-id` 与 `adaptive`/effort 标签），以及 Google `thoughtsTokenCount → reasoning_tokens` 和 `managedGoogleThinking` 观测。
4. `abc7a34a`（`2.0.94`，详见[跨协议 Agent 兼容性与错误契约方案](2026-11-19-ai-proxy-cross-protocol-agent-compat.md)）：① 重写 `managedPublicError(ctx, status, reason)`（零改动 `pkg/ai/clientresponse`），对公开文本拒绝返回 `invalid_request_error`/`permission_error`/`request_too_large` + `x-should-retry: false` + `x-request-id`（保留 `resource_reference_*` 原码及媒体/内部 `managed_execution_error` 隔离），并经 `managedSafeProtocolDetail` 输出脱敏 `code=... field=...` Warn 日志；② `/v1/responses` 放行无状态 Agent 提示字段与 `null`/`""` 边界、非 OpenAI/Azure 上游启用 `OmitStore`、跨协议静默跳过无明文的加密/摘要 `reasoning` 历史项，回程 SSE 拍板严守 `R05`（`D1=B1`）；③ `/v1/messages` 支持 `thinking.type: "adaptive"` + `output_config.effort` 映射 `ReasoningEffort`，并对含 `image` 的 `tool_result` 生成伴随 `role:"user"` 多模态消息；④ `qwen.go` 修复 `dashscope_text` `Temperature`/`PresencePenalty` 显式 `0` 值及 `enable_thinking` + 强制 `tool_choice` 冲突拒绝，新增 `qwenEnableCompatible` 桥接字段清洗（其中 `H1–H3` 三处边界偏差已在本 v4 定稿修正）。

后续获批启动代码实施时，直接基于 `abc7a34a05f3cb9d1fc34d3e2c6a032696b48163` 创建两个独立 `git worktree`（一个 `--detach` 只读工作树固定作为基线 B 供基准测试与差分对照，一个功能分支工作树 `feat/ai-proxy-canonical-ir` 用于方案 C 开发），无需从旧分支做任何代码 cherry-pick，且完全不触碰主检出中未跟踪的并行预案（如 [Higress 2.2.6+ 插件同步与发布预案](2026-11-19-higress-2.2.6-plugin-sync-and-release.md) 与外层权威汇总 [Higress v2.2.6 升级与同步确认方案](../../../docs/update-2.2.6/README.md)）。

范围包括当前托管文本生成已经支持的跨线协议转换：三个客户端协议 `openai_chat`、`openai_responses`、`anthropic_messages`，以及 Chat 兼容、DashScope text、DashScope multimodal 的现有可达转换，并在同一方案 P4 迁移已有 Gemini `generateContent` 原生转换和 Moonshot 特殊流式响应适配。M 按实际线协议及适配行为计算，不按供应商品牌数量计算；共享 Chat 协议的供应商复用 codec。

**唯一启用谓词固定为 `clientProtocol != target.WireFormat`**（涵盖显式跨协议配置，以及 `C04` 逻辑 `openai_chat` 入口转 Gemini `generateContent`、`C05` 逻辑 `openai_chat` 入口配 `NativeQwen()` 转 `dashscope_*`）。同线协议路径（`C06` 原生 `Responses`/`Messages`/`DashScope` 的 `auto` 与 `passthrough`，以及通用 `openai_chat → chat_completions`）继续走原字节通道与既有字节投影，保留全部未知合法原生字段，不新增 IR 准入收窄。此方案不新增尚未开放的协议组合、模型能力、托管工具、资源解析或输出模态；embeddings、rerank、Completions/FIM、媒体任务不进入本轮文本 IR，仍须做受影响范围回归（含 `2.0.93` `visual_input` 回归）。

## 协议复审与全链路源码审查结论

官方事实统一记录在[官方 API 语义核查](../2026-11-18-canonical-ir-official-api-research.md)，含 OA（13 条）、AN（12 条）、DS（6 条）、GE（4 条）、SE（1 条）共 36 条规则及就近官方链接。下文引用规则 ID 时，以该说明对应小节为准。官方支持、当前平台支持和本方案定稿分别记录；最新版网页不是已冻结出口的完整能力证明。

### 第二轮官方协议复审（R01—R09，已按 `2.0.94` 校准）

| 复审项 | 源码实况（`abc7a34a` / `2.0.94`） | 修订决定 |
| --- | --- | --- |
| R01 冻结时点 | 选定目标、销售身份及凭据先于 `prepareManagedSelectedRequest` 固定；`prepareManagedExecution` 在最终编码后计算 `OutboundBodyDigest`、`s.requestText` 与 `s.cacheMode` | 选定模型、销售身份及凭据在转换前固定；实际出站 body digest、估算文本与缓存模式在最后一次改写后计算；保留原 attempt 创建与发送顺序 |
| R02 Token 范围 | Qwen `buildQwenGenerationRequest` 调 `getMaxTokens()` 将两类上限混写为 `parameters.max_tokens`；Gemini `buildGeminiChatRequest` 只读 `MaxTokens`，静默丢弃 `MaxCompletionTokens` | IR 保留限制来源和范围；Gemini 补齐 `maxOutputTokens` 映射，DashScope 按冻结模型能力区分 `max_tokens` 与 `max_completion_tokens`；参见 [OA02](../2026-11-18-canonical-ir-official-api-research.md#oa02)、[DS01](../2026-11-18-canonical-ir-official-api-research.md#ds01) |
| R03 缺省与零值 | `2.0.94` 已将 `qwenTextGenParameters.{Temperature,PresencePenalty}` 改为 `*float64`，但 Messages `max_tokens:0` 与 `Temperature:0`/`TopP:0`（`claude.go:243-244`）、Chat `model.go:68`、DashScope `Seed:0`（`qwen.go:872`）、Gemini `Temperature:0` 与 `int64` penalties、Chat 单串 `stop` 仍丢零值、截断或解析失败 | presence、null 与显式 `0`/`false` 分别保存（同时兼容 `2.0.94` 对 `previous_response_id`/`conversation`/`background`/`tool_choice` 为 `null`/`""` 放行，以及 Responses `assistant.content:[]` 与 `function_call_output.output:[]` 归一 `""`）；跨协议无等价的 `max_tokens:0` 预热请求前置明确 `400` 拒绝，严禁丢掉 `0` 后发起计费生成；参见 OA03、[OA04](../2026-11-18-canonical-ir-official-api-research.md#oa04)、[AN02](../2026-11-18-canonical-ir-official-api-research.md#an02)、[AN09](../2026-11-18-canonical-ir-official-api-research.md#an09) |
| R04 工具选择 | `2.0.94` 已在 `qwen.go:447-454` 拦截 DashScope `enable_thinking` + 强制 `tool_choice` 冲突；但 Messages `tool_choice!=nil` 时仍一律强写 `parallel_tool_calls:true`，`claude_to_openai.go:318` 未拦截非函数 `claudeTool.Type`，Gemini 完全忽略 `ToolChoice`/`Stop`/`Seed`/`ResponseFormat` | 仅显式并行开关才输出；补齐 Gemini 工具配置与停止词；Thinking 下强制工具及无等价执行环境的 Anthropic 内置服务端工具（`bash_*`/`text_editor_*`/`computer_*`/`tool_search_*`）前置 `400` 拒绝，不静默退化为 `auto` 或空 schema 函数；参见 AN07、[DS02](../2026-11-18-canonical-ir-official-api-research.md#ds02) |
| R05 增量模式 | `2.0.91` 已改为 `streaming && (len(Tools)==0 \|\| enableThinking)` 并补增量工具去重，但差分状态存于 `wrapper.HttpContext`；`2.0.94`（`D1=B1`）拍板回程 SSE 严守下游 `R05` 输出 `response.reasoning_text.delta/done` | 由冻结模型能力与调用模式决定显式 `incremental_output` 并与 decoder 绑定；全部累计差分与工具去重状态收归 per-attempt decoder 实例；Responses 回程 SSE 继续严守 `R05`；参见 [DS03](../2026-11-18-canonical-ir-official-api-research.md#ds03) |
| R06 Gemini 历史与多模态 | `buildGeminiChatRequest` 丢弃历史 `ToolCalls`、原样发 `role:"tool"` 致 400、多 `system` 后项覆盖前项；`thought:true` 被拼入可见正文；托管路径把远程图像 URL 塞入 `inlineData.data` | P4 补齐 `functionCall`/`functionResponse`（按关联恢复函数名，对象参数用 `RawMessage` 禁经 `float64`）、多 `system` 合并、`thought` 分离与 `thoughtSignature` Google 归属；托管路径远程 `http(s)://` 图像 URL 前置 `400` 拒绝（仅收 Data URL）；参见 [GE01](../2026-11-18-canonical-ir-official-api-research.md#ge01) |
| R07 版本与接口家族 | Anthropic 固定 `2023-06-01` 头（兼容 `2.0.91/2.0.94` 的 `adaptive` + `output_config.effort`）；Google 存在 Interactions 新家族 | 能力键固定 supplier、model、endpoint/API family、API revision、mode；不升级 `anthropic-version` 头，不将 Interactions 事件混入 `generateContent`；参见 [AN01](../2026-11-18-canonical-ir-official-api-research.md#an01)、[GE01](../2026-11-18-canonical-ir-official-api-research.md#ge01) |
| R08 公开身份与持久化 | 资源恢复先于语义解码；缓冲 JSON 与 Router 流式对 Redis 别名写失败有不同现网合同（Issue #12）；空原 ID 存在碰撞与跨轮 `Seed` 风险 | 严格拆分缓冲未发头 `503` 阻断与 Router 已发头流式保终态记 `fact_gap` 两支；缺失源 ID 槽位采用带本轮唯一盐值的合成 origin key，类型化投影不再经 JSON rewrite |
| R09 验证依据 | 仅做 B/C 对照会继承 `2.0.94` 仍存的丢零值、忽略参数或 `H1–H3` 边界偏差 | 每项同时具备官方规则、平台合同与独立期望；所有旧→新行为差异定稿于 `behavior-deltas.md`，不事后篡改 golden 使测试通过 |

### 第三轮与第四轮全链路源码与平台合同阻塞项修正（B01—B08，已按 `2.0.94` 复审定稿）

| 编号 | 审查发现的方案缺口／源码冲突 | 定稿修正方案 |
| --- | --- | --- |
| **B01** 别名写失败双支合同 | v2 FN19/T22 将“保存失败不公开完成”写成全局规则，直接冲突 Issue #12 回归（`managedRouterResourceTail`、`responses_incident_test.go`、`managed_protocol_incident_test.go`） | 明确分两支：① **缓冲 JSON / HTTP-call（未发响应头）**：Redis 写失败返回 `503` 且 `DeliveryState="failed"`，不公开完成与新别名；② **Router 增量 SSE（200 头与前序流已公开）**：终态块在 Redis 回调前暂缓发送（“不提前公开”），若写失败则记 `resource_reference_write_failed`（`fact_gap`），**仍必须注入已验证 `response.completed` 且保持 `DeliveryState="succeeded"`**，仅在 Turn 2 引用未落库 ID 时拒绝 `400` |
| **B02** 空源 ID 与跨轮 `Seed` 碰撞 | `persistManagedResourceAliases` 跳过空 `Original` 或 `Original == s.callID`，而 Turn 2 `restoreManagedResourceReferences` 对 `input[]` 中所有 `item_pf_*`/`call_pf_*` 强制 MGET，未命中即报 `400`；若用固定裸串 `"msg_0"` 又会被第 183 行 `s.publicAliases.Seed()` 预种导致跨轮复用旧公开 ID | 当上游缺失原生 `ItemID`/`CallID`（如 Chat/DashScope 无条目 ID、Gemini 无调用 ID）时，在 `ProjectCanonical`/`CanonicalStreamProjection` 内按槽位生成**带本轮唯一盐值的非空局部 origin key**（`salt` 优先取非空上游 `response.id`，否则取 `policy.RequestID`；格式 `<salt>:item:<choice>:<item>` 与 `<salt>:call:<choice>:<tool>`）：非空且不等于裸 `s.callID`（正常落库 `Native:false` 供 Turn 2 MGET 命中），同流跨帧稳定，跨轮绝不与 `Seed()` 碰撞；顶层缺失 `Response.ID` 仍传裸 `policy.RequestID` 以免伪造 `previous_response_id` 续接 |
| **B03** 同线旁路、Fallback 隔离与 Qwen 兼容单策略收口 | v2 FN01 无条件入口解码会破坏 C06 同协议未知字段合同；`managed_text_execution.go:489` 浅拷贝 `removedTools` map 会污染备目标；且 `2.0.94` 新增 `sanitizeQwenCompatibleChatRequest` 后，同线 `openai_chat → qwen compatible` 与跨线 `responses/messages → qwen compatible` 若双处硬编码规则将产生漂移（且 `qwen.go:1214-1222` 误删了 `content[].cache_control`） | 仅当 `clientProtocol != target.WireFormat` 时启用 IR；混合主备目录首次命中跨线目标时延迟解码缓存只读 `baseCanonicalRequest`，`FilterCanonical` 按目标独立计算 `removed`；在 `provider` 抽出单一冻结策略 `qwenCompatibleChatPolicy(mappedModel)`（保留 `messages[].content[].cache_control`、仅剥离 `tools[]` 与消息外层 `cache_control` 及桥接伪影、统一 JSON 顶层 `preserve_thinking: true` vs 原生 `parameters.preserve_thinking`），供 `EncodeCanonicalRequest` 与同线 `sanitizeQwenCompatibleChatRequest` 共用 |
| **B04** 异常部分响应与 Writer 闭合 | v2 F06 漏列 `managed_public_partial.go`、`managed_public_supplier_partial.go`、`managed_supplier_google.go`、`managed_public_resources.go`、`managed_metering.go`；FN10 方法名误写；`CanonicalStreamWriter` 仅有 `Write` 无法输出携带已累积 `incomplete` 条目的 `response.failed` | 补齐 F05/F06 文件边界，修正 FN10 为 `buildChatCompletionStreamingResponse`，明确 F04 保留 `chatCompletionRequest` 供非托管 provider 使用；为 `CanonicalStreamProjection` **与** `CanonicalStreamWriter` 同时定义显式 `Finish(...)` 和 `Fail(...)` 生命周期方法，并把 `publicPartialResponse` / `publicSupplierPartialStream` 迁入新路径 |
| **B05** `2.0.91–2.0.94` 计量、缓存模式与缓冲继承 | 移除 `r.chat` 串联后，`finishManagedRouter` 缺 `r.supplier` 的 `managedEstimateTextBytes` 文本估算分支、流式 `thinking` 与未报告 usage 清零门控可能断链、`2.0.94` `qwen.go:1214-1222` 误删 `content[].cache_control` 致 `managed_execution.go:886` `s.cacheMode` 误判 `implicit`、Gemini/Moonshot 缺直接 `clientresponse.Usage` 提取 | 在原始供应商流观测器补齐有界 `managedEstimateTextBytes` 估算文本收集、保留原始 `thinking` 观测与未报告 usage 清零门控；修复 `H3` 保留百炼兼容 `messages[].content[].cache_control` 恢复 `s.cacheMode == explicit`；补齐 `ReadSupplierUsage` 直接从 Gemini `usageMetadata`（遵循 GE02 精确 `big.Int` 规则）和 Moonshot `choices[0].usage` 构造展示 `Usage`；Qwen 增量与累计差分状态全部迁出 `HttpContext` |
| **B06** 官方规则、下游合同、`2.0.94` 兼容与 `H1–H3` 拍板 | 需同时对齐 36 条官方规则、8 种 `ResponseProfile`、`2.0.94` 本地错误契约（`managedPublicError` + 脱敏日志）、Agent 兼容规则及第四轮核实的 `H1–H3` 偏差 | 补齐 `canonical.RejectionError` 接入 `managedSafeProtocolDetail` 并严守 `2.0.94` 公开文本拒绝包络（不动 `clientresponse` `local-reply.v1`）；完整保留 8 组合 `ResponseProfile`；写死 `H3`（保留 `content[].cache_control`）、`H1`（非 `null` `prompt` 报 `400`、`moderation`/`top_logprobs` 登记忽略）、`H2`（`claudeTool.Type` 校验与含图 `tool_result` 分目标处理）及 `2.0.94` 不透明 `reasoning` 跳过规则（详见 `behavior-deltas.md` 定稿表） |
| **B07** 基准测试落点与固定 `benchstat` | `./provider` 无法覆盖主包 `main` 内的双次 `fixedtools.Filter`、原始流删填 usage 往返和 `StreamProjection` 再解析；原环境未装 `benchstat` | 主基准 `BenchmarkProtocol(Request\|Stream)Pipeline` 落于 `extensions/ai-proxy` 根包 `.`，显式固定 `GOMAXPROCS=1,4`、注入确定性 ID 源剥离 `crypto/rand` 噪声、补 `runtime.ReadMemStats` 与 `wasip1/wasm` 线性内存峰值采样；统一使用离线预装的固定版本 `benchstat` 二进制（路径 `/home/cloudyi/go/bin/benchstat`，`golang.org/x/perf v0.0.0-20261117185222-4febdb082b2c`，SHA256 `8e60b080683bed0eca0bbf2a6341f56c3d7d82071bbb9f69e3af7dee8dc51222`），不采用替代统计脚本 |
| **B08** 真实发布爆炸半径控制 | `pkg/ai/clientresponse` 被 10 个兄弟插件引用、`pkg/ai/fixedtools` 被 2 个兄弟插件引用；`ai-proxy 2.0.94` 已正式入库登记 | `scripts/package-plugins.py:72-77` 比对已注册包时显式排除 `"source"`，未变 `.wasm` 的 ~35 个无关 Go 插件自动复用原包，绝非 46 个全升；F07/F11 将新 typed 入口放入独立 `canonical.go`（零 `init()` 副作用、不改旧函数体），`ai-proxy` 候选从 **`2.0.95+`** 起跳，P5 用 `make build-all && python3 scripts/package-plugins.py prepare` 实测并仅对 `.wasm` SHA256 实际变化的插件同步升版，与 [Higress 2.2.6+ 同步预案](../../../docs/update-2.2.6/02-plugin-server-sync-and-release.md) 协调单写窗口 |

不能由官方资料确认的 Moonshot 历史嵌套 `choices[0].usage` 仅作为当前实现兼容夹具保留，不推广为供应商通用协议保证。

## 对原开销分析的核查

| 原判断 | 核查结论 | 对 C 的影响 |
| --- | --- | --- |
| 内存转换不增加一次网络转发 | 当前协议转换与供应商适配在 ai-proxy 内完成；转换本身没有额外 HTTP 跳转。网络发送仍由既有 Router／受支持的 HTTP call 路径负责 | C 复用既有唯一发送方，不改变路由、重试、fallback 和请求归属；托管 Gemini 亦禁止发起远程图片下载请求 |
| 每请求 0.2～1.5 ms、每片 0.05～0.2 ms | 原文没有附基准环境、负载或回执，不能作为测量值 | 先在固定 `abc7a34a` 快照测 B；宿主 Go、Wasm 转换与真实端到端延迟分开报告 |
| 相对 TTFT 占比小于 0.2% | 使用原文极值，`1.5 / 500 = 0.3%`；即使该范围成立，也不能给出统一小于 0.2% 的结论 | 不使用该比例作为重构依据或验收结果 |
| 请求只多一份中间字节切片 | 中间 Chat JSON 确实存在，但整条链还有双次 `fixedtools.Filter`、3 次 `decodeManagedJSON` 整包拷贝、字段改写和最终报文 | 总分配和峰值内存必须在 `extensions/ai-proxy` 主包完整链路测量，不能用中间 JSON 大小代替 |
| Base64 大请求让内存翻倍 | 会放大中间缓冲成本；翻倍比例尚无实测依据 | 大图场景同时测 `B/op`、`runtime.ReadMemStats` 存活峰值、`wasip1/wasm` 线性内存高水位及并发影响 |
| 原始计费观测不受内容转换影响 | 当前原始 usage 观测与内容转换分离；这项设计必须保留。响应侧当前需剥离／回填旧转换器中的机器整数 usage 以恢复精确数值 | IR 不生成计费事实，不使用内容转换器的默认零值；保留 `2.0.92–2.0.94` 原始计量维度 |
| C 等于一次解码加一次编码、零拷贝 | 可作为转换核心的方向，不能作为整条插件链的字面保证。输入校验、独立观测和 JSON Schema 联合类型仍需解析；字符串及结构体仍分配内存 | 验收首先要求“跨线路径无跨 codec 的中间完整 Chat JSON/SSE”，并消除新路径安全投影中的编码后再解析 |
| N + M 使复杂度线性 | 适用于适配实现的组织方式；兼容矩阵和验证量不会因此降为 N + M | 测试保留所有已开放组合、8 种下游 `ResponseProfile` 及其协议差异 |

`json.RawMessage` 可延迟 JSON 解码，但其 `UnmarshalJSON` 会复制输入，因此不能自动提供零拷贝；见 [Go 1.26.3 官方文档](https://pkg.go.dev/encoding/json@go1.26.3#RawMessage.UnmarshalJSON)。首轮使用固定工具链和标准 JSON 库，不引入 `unsafe`、对象池或自制序列化器；Data URL 转 `inlineData` 或 Messages Base64 转 Data URL 时仅做外层前缀切分与拼接，不解码再编码图像字节。

## 当前调用链与改造位置

当前跨线请求链（`abc7a34a` / `2.0.94`）：

```text
prepareManagedSelectedRequest
  → prepareManagedTools（首次 fixedtools.Filter）
  → managedProtocolProfile.PrepareRequest
      → Responses / Messages 转换器编码中间 Chat JSON（含 sjson 桥接字段与 StripClaudeInternalMessageFields）
  → fixedtools.Filter 再次应用冻结的移除结果
  → decodeManagedJSON 整包校验模型未漂移
  → ManagedAdapter.Prepare
      → Qwen / Gemini 再次解码中间 Chat JSON，编码 DashScope / Gemini JSON
  → prepareManagedExecution 计算 s.requestText、s.cacheMode 与 OutboundBodyDigest → 既有唯一发送方
```

当前普通响应与异常部分响应链：`convertManagedSupplierResponse`（以及非 `succeeded` 分支的 `publicPartialResponse` / `publicSupplierPartialStream`）先剥离原始 usage，经 `ManagedAdapter.ConvertNativeResponse` 生成中间 Chat JSON/SSE，回填精确 usage 后再由 `managedProtocolProfile.ConvertResponse` 生成客户端协议，最后经 `clientresponse.Project` 二次解析 JSON 完成公开投影与别名重写。

当前 Router 流式链：`managedRouterSupplierStream.push` 解析原生事件、观测事实、剥离 usage，调用供应商转换器生成中间 Chat SSE；随后再次解析 Chat 事件、清理合成 usage，送入 `managedChatStream` 与客户端转换器生成客户端 SSE，最后再由 `StreamProjection.Append` 逐帧反序列化 JSON 执行白名单裁剪与别名替换。

关键源码入口：

- [请求编排](../../plugins/wasm-go/extensions/ai-proxy/managed_execution.go)、[重试与主备目录](../../plugins/wasm-go/extensions/ai-proxy/managed_text_execution.go)、[固定工具准入](../../plugins/wasm-go/extensions/ai-proxy/managed_tools.go)、[计量维度观测](../../plugins/wasm-go/extensions/ai-proxy/managed_metering.go)。
- [协议准备与响应转换](../../plugins/wasm-go/extensions/ai-proxy/managed_protocol.go)、[供应商适配](../../plugins/wasm-go/extensions/ai-proxy/provider/managed_adapter.go)、[Responses 转换](../../plugins/wasm-go/extensions/ai-proxy/provider/responses.go)、[Messages 转换](../../plugins/wasm-go/extensions/ai-proxy/provider/claude_to_openai.go)、[Qwen 转换](../../plugins/wasm-go/extensions/ai-proxy/provider/qwen.go)、[Gemini 转换](../../plugins/wasm-go/extensions/ai-proxy/provider/gemini.go)。
- [普通供应商响应](../../plugins/wasm-go/extensions/ai-proxy/managed_supplier.go)、[Google/Moonshot 观测](../../plugins/wasm-go/extensions/ai-proxy/managed_supplier_google.go)、[Router 响应编排](../../plugins/wasm-go/extensions/ai-proxy/managed_router.go)、[供应商流式处理](../../plugins/wasm-go/extensions/ai-proxy/managed_router_supplier_stream.go)、[Router 投影](../../plugins/wasm-go/extensions/ai-proxy/managed_router_projection.go)、[异常部分响应](../../plugins/wasm-go/extensions/ai-proxy/managed_public_partial.go)、[供应商部分流](../../plugins/wasm-go/extensions/ai-proxy/managed_public_supplier_partial.go)、[公开资源持久化](../../plugins/wasm-go/extensions/ai-proxy/managed_public_resources.go)、[共享安全投影](../../plugins/wasm-go/pkg/ai/clientresponse/response.go)。

## 目标架构

```mermaid
flowchart LR
    C["客户端 JSON"] --> D["按需客户端解码与边界校验 (client != target.WireFormat)"]
    D --> R["只读规范 Request"]
    R --> T["目标副本: 工具策略 FilterCanonical + 能力校验 ValidateCanonicalTarget"]
    T --> U["供应商编码 EncodeCanonicalRequest"]
    U --> N["prepareManagedExecution 摘要/缓存模式 + 既有唯一发送方"]
    N --> S["原始响应或原始 SSE"]
    S --> O["原始事实观测 + 有界估算文本 + 展示 Usage 提取"]
    S --> V["供应商解码与 per-attempt 增量归一化"]
    V --> E["规范 Response 或 Event"]
    O --> F["既有账务与执行事实 (含 thinking_mode / cache_mode)"]
    O --> P["客户端类型化安全投影 (含 ResponseProfile 与带盐槽位 Alias)"]
    E --> P
    P --> W["客户端编码与 SSE 输出 (Write / Finish / Fail)"]
```

IR 采用共享叶子包 `plugins/wasm-go/pkg/ai/canonical/`，供 `ai-proxy/provider`、`pkg/ai/fixedtools` 和 `pkg/ai/clientresponse` 同时引用（依赖有向无环：`ai-proxy` → `provider` → `clientresponse` / `fixedtools` → `canonical`）。该包只定义纯协议内容类型与局部不变量，仅导入 Go 标准库，绝不导入 `provider`、`wrapper`、发送器、Redis 或计费逻辑。

协议解码、目标能力校验、供应商映射及客户端编码留在 `ai-proxy/provider/`，复用私有 wire DTO；`canonical` 不依赖任何 codec。沿用显式协议枚举分支，不新增动态插件注册框架或 `init()` 全局副作用。

### 三类 IR 与核心类型精确定义（F01）

核心 IR 严禁使用动态 `any` / `interface{}` 载荷或无约束 `Extras` map（泛型类型形参约束 `Optional[T any]` 不属于动态空接口逃逸）；`json.RawMessage` 仅用于明确归属的 JSON Schema、对象形态工具参数与供应商不透明续接载荷。

```go
package canonical

import "encoding/json"

type Protocol string

const (
	ProtocolOpenAIChat          Protocol = "openai_chat"
	ProtocolOpenAIResponses     Protocol = "openai_responses"
	ProtocolAnthropicMessages   Protocol = "anthropic_messages"
	ProtocolDashScopeText       Protocol = "dashscope_text"
	ProtocolDashScopeMultimodal Protocol = "dashscope_multimodal"
	ProtocolGeminiGenerate      Protocol = "gemini_generate_content"
)

type Presence uint8

const (
	Absent Presence = iota
	Null
	Present
)

// Optional 精确区分缺省、显式 null 与显式值（含 0、false、空串、空切片/空 map）。
type Optional[T any] struct {
	State Presence
	Val   T
}

// RejectionError 携带固定枚举原因码与脱敏字段/条目名（仅允许 [a-zA-Z0-9_.-] 且长度 <=64，绝不含用户正文/ID/Token 原值），
// 供 DecodeCanonicalRequest / ValidateCanonicalTarget / EncodeCanonicalRequest 统一上报给 managedSafeProtocolDetail。
type RejectionError struct {
	Code  string // 如 "unsupported_stateful_reference"、"unsupported_tool_type"、"conflicting_thinking_tool_choice"
	Field string // 如 "previous_response_id"、"prompt"、"background"、"tool_search"、"tool_choice"
}

func (e RejectionError) Error() string {
	if e.Field == "" {
		return e.Code
	}
	return e.Code + ":" + e.Field
}

type LimitSource uint8 // LimitNone | LimitMaxTokens | LimitMaxCompletionTokens | LimitMaxOutputTokens
type LimitScope uint8  // ScopeSourceDefined | ScopeVisibleOnly | ScopeReasoningAndVisible

type OutputLimit struct {
	Source LimitSource
	Scope  LimitScope
	Value  Optional[int] // 显式保留 0 以识别并拦截 AN02 max_tokens:0 预热请求
}

type Sampling struct {
	Temperature      Optional[float64]
	TopP             Optional[float64]
	TopK             Optional[int]
	PresencePenalty  Optional[float64]
	FrequencyPenalty Optional[float64]
	Seed             Optional[int64]
	Stop             []string // 保留显式空数组 vs 未设置；入口按 OA03 校验 <=4 项且无混合类型
	StopPresent      bool
	N                Optional[int]
	Logprobs         Optional[bool]
	TopLogprobs      Optional[int]
}

type ThinkingMode string // "" | "enabled" | "disabled" | "adaptive"

type ThinkingConfig struct {
	Mode             ThinkingMode
	BudgetTokens     Optional[int]
	Effort           Optional[string] // "none"|"minimal"|"low"|"medium"|"high"|"xhigh"|"max"
	PreserveThinking Optional[bool]   // DS06 显式或按冻结模型能力派生的历史思考保留意图
}

type OpaqueOrigin struct {
	Protocol Protocol
	Supplier string // "anthropic" | "openai" | "google" | "qwen"
}

type CacheOrigin uint8 // CacheOriginEphemeralControl | CacheOriginOpenAIPromptCache

type CacheBoundary struct {
	Origin CacheOrigin
	Mode   string // "ephemeral" 或 Responses breakpoint mode
	TTL    string // "" | "5m" | "1h" | "30m" | "12h"（OA08 / AN05：严禁跨体系静默改标）
}

type CachePolicy struct {
	PromptCacheKey       Optional[string]
	PromptCacheRetention Optional[string] // OA08 独立保留策略（如 "24h"/"in-memory"/"30m"/"12h"），不与块级 TTL 混同
	RequestBoundary      *CacheBoundary   // 同时承接 OpenAI prompt_cache_options 与 Anthropic 顶层 claudeTextGenRequest.CacheControl
}

type ResponseFormatKind string // "" | "text" | "json_object" | "json_schema"

type ResponseFormat struct {
	Kind        ResponseFormatKind
	Name        string
	Description string
	Schema      json.RawMessage // DS05 / RC-01：原样保留 JSON Schema，不经 map[string]any 损大整数或改写 schema
	Strict      Optional[bool]
}

type ArgumentsKind uint8 // ArgsText（Chat/Responses 原字符串）| ArgsObject（Messages/Gemini RawMessage 保大整数精度）

type Arguments struct {
	Kind   ArgumentsKind
	Text   string
	Object json.RawMessage
}

type ImageDetail string // "" | "auto" | "low" | "high" | "original"（OA09）
type ImageSourceKind uint8 // ImageURL | ImageDataURL | ImageFileID

type ImagePart struct {
	Source    ImageSourceKind
	URL       string // 远程 URL 或完整 Data URL
	MediaType string
	Base64Ref string // Data URL 逗号后原切片引用，转 Gemini inlineData 或 Messages base64 零重编码
	FileID    string
	Detail    ImageDetail
}

type PartKind uint8 // PartText | PartImage | PartRefusal

type Part struct {
	Kind        PartKind
	Text        string
	Image       *ImagePart
	Refusal     string
	Annotations []json.RawMessage
	Cache       *CacheBoundary
}

type ItemKind uint8 // ItemMessage | ItemFunctionCall | ItemFunctionResult | ItemReasoning
type Role string    // "system" | "developer" | "user" | "assistant" | "tool"

type FunctionCall struct {
	ItemID           string
	CallID           string
	Name             string
	Args             Arguments
	ThoughtSignature string
	SignatureOrigin  OpaqueOrigin
}

type FunctionResult struct {
	ItemID       string
	CallID       string
	Name         string // 供 Gemini functionResponse 按关联恢复函数名
	Parts        []Part // 保留空结果（含 output:[] 归一 ""）、多文本块、Messages 含图块（按目标转伴随 user 或拒绝）及待拒绝文件块（OA06 / AN08）
	IsStringForm bool
	IsError      bool
	Cache        *CacheBoundary
}

type ReasoningItem struct {
	ItemID    string
	Text      []string
	Summary   Optional[[]string] // 精确区分显式空数组 summary:[]（2.0.94 跨协议静默跳过）与缺省/裸 {"type":"reasoning"}（400 拒绝）
	Signature string
	Redacted  string
	Encrypted json.RawMessage
	Origin    OpaqueOrigin
	Cache     *CacheBoundary // AN05：若源端在 Thinking 块附带 cache_control，解码/校验边界明确拒绝
}

type Item struct {
	Kind           ItemKind
	Role           Role
	MessageID      string
	Parts          []Part // Responses assistant 空 content:[]（同轮伴随 reasoning/function_call 时）容错归一为 "" 不报 400
	MessageIsArray bool
	Call           *FunctionCall
	Result         *FunctionResult
	Reasoning      *ReasoningItem
	Cache          *CacheBoundary
}

type ToolKind uint8 // ToolKindFunction | ToolKindFixedServer

type ToolDefinition struct {
	Kind        ToolKind
	FixedType   string          // 固定工具原始 type（如 "web_search"、"web_search_preview"、"code_interpreter"）
	Name        string
	Description string
	Schema      json.RawMessage // OA04 / AN12：避免 map[string]interface{} 经 float64 截断大整数枚举/常量
	Strict      Optional[bool]
	RawFixed    json.RawMessage
	Cache       *CacheBoundary  // AN05：保留 tools[].cache_control
}

type ToolChoiceMode string // "" | "auto" | "none" | "required" | "any" | "function" | "fixed"

type ToolChoice struct {
	Mode     ToolChoiceMode // tool_choice: null 归一为 Mode == ""（未设置）
	Name     string
	FixedRaw string
}

type FixedToolControls struct {
	EnableSearch          Optional[bool]
	EnableCodeInterpreter Optional[bool]
	SearchStrategy        Optional[string]
	SearchOptionsRaw      json.RawMessage
}

type Request struct {
	SourceProtocol      Protocol
	Model               string
	Stream              bool
	IncludeUsage        Optional[bool]
	Instructions        Optional[string]            // OA01：独立保留，不提前降级合入 Items
	SystemParts         []Part                      // AN02：Messages 顶层 system（保留单串/块数组与 cache_control）
	SystemIsArray       bool
	Items               []Item                      // 严格保持原顺序，不在入口预先合并 assistant/reasoning/function
	Sampling            Sampling
	Limits              OutputLimit
	ResponseFormat      ResponseFormat              // DS05 / RC-01
	Thinking            ThinkingConfig              // OA07 / AN03 / DS06
	Cache               CachePolicy                 // OA08 / AN05 / DS04 / GE03
	Tools               []ToolDefinition
	ToolChoice          ToolChoice
	ParallelToolCalls   Optional[bool]              // OA05 / AN09：仅表达并行许可
	FixedTools          FixedToolControls
	Store               Optional[bool]              // RC-05：仅在 target.SupportsStore 时输出
	Background          bool                        // RC-05：null/false 归一 false，跨协议 true 明确拒绝
	ServiceTier         Optional[string]
	User                Optional[string]
	Metadata            Optional[map[string]string] // OA03 / T01：支持区分 absent / null / map
	PreviousResponseID  Optional[string]            // OA12：null/"" 归一未设置；非空值资源恢复后若仍指向跨协议目标则拒绝
	ConversationPresent bool                        // OA12：仅非 null 且非 "" 时置 true，跨协议明确拒绝
}

type FinishCategory uint8 // FinishNone | FinishStop | FinishToolCalls | FinishLength | FinishContentFilter | FinishRefusal | FinishPauseTurn | FinishContextWindow | FinishAborted | FinishOverloaded | FinishUnknown

type FinishReason struct {
	Category     FinishCategory
	RawReason    string          // 保留供应商原始 finish_reason/stop_reason，未知值不默认当 stop（GE04 / T14）
	StopSequence Optional[string] // M06：保留真实 stop_sequence，不因供应商样例为 null 而覆盖
}

type Choice struct {
	Index    int
	Items    []Item
	Finish   FinishReason
	Logprobs json.RawMessage
}

type Response struct {
	ID          string
	CreatedAt   int64
	Model       string
	ServiceTier string
	Choices     []Choice
}

type EventKind uint8

const (
	EventResponseStart EventKind = iota + 1
	EventTextDelta
	EventRefusalDelta
	EventReasoningDelta
	EventReasoningSignatureDelta // AN04：独立 signature_delta 流式增量
	EventReasoningRedacted
	EventToolCallStart
	EventToolCallArgsDelta
	EventContentBlockStop
	EventChoiceFinish
	EventProtocolDone
	EventPing
	EventProviderError
)

type Event struct {
	Kind        EventKind
	ChoiceIndex int
	ItemIndex   int
	PartIndex   int
	ToolIndex   int
	ItemID      string // 上游源条目 ID（缺失时为空，由投影层按带盐槽位生成公开 ID）
	CallID      string // 上游源调用 ID（缺失时为空，由投影层按带盐槽位生成公开 ID）
	ID          string // 响应级源 ID（仅 EventResponseStart 等携带）
	Model       string
	CreatedAt   int64
	ServiceTier string
	Role        Role
	ToolName    string
	Text        string // 文本、refusal、thinking、signature、redacted 或函数参数增量原串
	Annotations []json.RawMessage
	Logprobs    json.RawMessage
	Finish      FinishReason
	RawError    json.RawMessage
}
```

### 必须保留的协议与平台合同语义

| 语义域 | IR 表示与出口/投影硬约束 |
| --- | --- |
| Developer、system 与 instructions | 分别保留 `Instructions`、`SystemParts` 与消息级 `developer`/`system` 原位置；仅在目标编码时按 `SupportsDeveloperRole` 映射为 `system`，Gemini 将多段 `Instructions`/`system`/`developer` 按序追加至 `systemInstruction.parts`，严禁后项覆盖前项（OA01、T02） |
| Token 限制与预热拒绝 | 保留 `Source`、`Scope` 与 `Optional[int]`；`max_tokens: 0` 或 `max_output_tokens: 0` 在无零生成预热能力的目标前置 `400` 拒绝；Gemini 正确编码 `maxOutputTokens`；DashScope 按冻结模型能力分流 `max_tokens` 与 `max_completion_tokens`（OA02、AN02、DS01、R02、R03） |
| 采样、停止词与结构化输出 | 全链路保留显式 `0`（修复 `Temperature:0`/`TopP:0` 在 Messages `claude.go:243-244`、Chat `model.go:68`、DashScope `Seed:0` `qwen.go:872`、Gemini `gemini.go:353` 丢失及 `gemini.go:361` `int64` 罚项截断；继承 `2.0.94` `qwen.go:870,874` `*float64`）；Qwen `top_p == 1.0 → 0.999999` 作为已登记 `compatible` 保留（`<0` 或 `>1` 边界 `400` 拒绝）；Chat `stop` 支持单串或 `<=4` 项字符串数组，空数组/超 4 项/混合类型明确处理（OA03）；`ResponseFormat` 区分 `text`/`json_object`/`json_schema`+`strict`，不支持目标禁止静默退化为 `json_object` 或改写用户 schema（DS05、RC-01） |
| Thinking 与不透明载荷 | 区分 `enabled`/`disabled`/`adaptive`、`budget_tokens`、`effort` 与 `preserve_thinking`（DS06，且区分 Qwen 兼容模式 JSON **顶层** `preserve_thinking: true` vs DashScope 原生 `parameters.preserve_thinking`）；Messages `2023-06-01` 入口保留 `adaptive` + `output_config.effort`（`low→"low"`、`medium`/缺省→`"medium"`、`high\|max→"high"`）及 `stripCchFromBillingHeader`（`; cch=` 剥离）；历史明文、summary、`signature`（含 `signature_delta`，AN04）、`redacted_thinking`、`encrypted_content` 与 Gemini `thought`/`thoughtSignature` 分离且带 `OpaqueOrigin`，同系回放保真（空明文带签名块不删），Responses 跨协议无不透明回放能力时静默跳过加密/摘要 `reasoning`（含 `summary:[]`，仅裸 `{"type":"reasoning"}` 报 `400`），回程 SSE 严守 `R05`（`D1=B1` 输出 `response.reasoning_text.delta/done`）（OA07、OA13、AN03、AN04、GE01） |
| 缓存策略与边界序 | 区分 OpenAI `prompt_cache_key`/`prompt_cache_retention`（`30m`/`12h` 等）与块级 `cache_control`（`5m`/`1h`）及 Google `cachedContent`（OA08、AN05、DS04、GE03）；**修复 `2.0.94` `H3`**：百炼 Qwen 兼容模式保留 `messages[].content[].cache_control`（仅删 `tools[]` 与消息外层 `cache_control`），确保百炼显式缓存生效且 `managed_execution.go:886` `s.cacheMode == explicit`；Messages 校验 `tools → system → messages` 前缀序、混合 TTL 长者在先、Thinking 块禁标 `cache_control`；多条 assistant 合并时将消息级断点迁移至对应片段末尾内容块，同位冲突断点明确 `400` 拒绝（`2026-11-04-responses-chat-history-vision.md`） |
| 多模态图像输入 | 保留图文顺序、URL/Data URL、`media_type`、含 `"original"` 的 `ImageDetail`（OA09）；出口按 `AllowedImageDetails` 校验，不支持 `"original"` 或 `file_id` 时明确 `400` 拒绝；`dashscope_text` 拒绝任何图像块（含 Messages 多模态 `tool_result` 中的图像）；托管 Gemini 仅接受 Data URL，远程 `http(s)://` 图像 URL 前置 `400` 拒绝（满足 P05 零额外网络往返） |
| 函数声明、工具结果与固定工具 | 区分 `ItemID` 与 `CallID`；**落实 `H2`**：`claudeTool.Type` 仅 `""`/`"custom"` 归入普通函数、已登记工具归入 `fixedtools`，其余 Anthropic 专有内置服务端工具（`bash_*`/`text_editor_*`/`computer_*`/`tool_search_*`）前置 `400 unsupported_tool_type`；Messages `tool_result` 须紧跟对应 assistant 工具轮且先于同 user 轮普通文本（AN08），含 `image` 的 `tool_result` 发往视觉目标（`Chat`/`dashscope_multimodal`/`Gemini`）继承 `2.0.94` 伴随 `role:"user"` 多模态消息（`compatible`），发往纯文本 `dashscope_text` 或含文件/文档块前置 `400` 拒绝，Responses `function_call_output` 含图保持 `400` 拒绝（OA06）；`tool_result.is_error: true → Chat/DashScope` 登记为 `compatible`（保留错误文本；Gemini 结构化保留）；固定工具与同名普通函数严格按 `ToolKind` 隔离（A05） |
| 下游公开响应与本地拒绝合同 | `clientresponse` 类型化投影完整执行 [downstream-responses.md](../../../ocloudmodelfusion/docs/contracts/downstream-responses.md) 与 [downstream-response-profiles.md](../../../ocloudmodelfusion/docs/contracts/downstream-response-profiles.md)：保留 8 种合法组合（`A-P01`）、`qwen` Chat `C04/C05`、Responses `R04` `x_details[]`、Messages `M04` `message_start` 裁剪、`openai` 503 `E04`、Chat tool `content:null`（`C02`）与非流式 `refusal`/`incomplete` 非空消息 ID（`RC-04`）；**严守 `local-reply.v1` 零改动 `clientresponse`，同时完整保留 `2.0.94` `managed_response.go:76-156` 公开文本本地拒绝契约（`invalid_request_error` + `x-should-retry: false` + `x-request-id` + 脱敏 `code/field` 日志 + 媒体/内部 `managed_execution_error` 隔离）** |

## 函数级实施设计

`canonical.Protocol` 仅描述客户端输入/输出语法，`provider.CanonicalTarget` 描述已冻结的供应商线协议、API revision、模型及能力集合。客户端解码器固定平台已登记输入合同（Messages 固定 `2023-06-01`），不随客户端请求头动态切换语法版本；供应商出口版本由 `CanonicalTarget.APIVersion` 独立控制。

### 请求入口、固定工具与旧函数迁移（FN01—FN08）

| 编号 | 当前函数 → 定稿改法 | 调用链与完成标准 |
| --- | --- | --- |
| FN01 | `onManagedRequestBody` → 保留 HTTP/JSON 基础检查、`bodybasis`、`s.publicRequest` 原字节捕获及 `restoreManagedResourceReferences`；不在入口无条件解码 IR | 同线协议请求原样流转（保护 C06 未知原生字段）；跨线请求在目标准备阶段首次命中时解码并缓存只读 `s.baseCanonicalRequest`，原字节继续用于摘要、回显 `RequestFields` 与来源证据 |
| FN02 | `newManagedProtocolProfile`、`validateManagedRouterProfile` → 保留组合准入；配置解析新增 `resolveManagedCanonicalTarget(c)` | 生成冻结的 `CanonicalTarget`；能力来自已登记配置、官方规则与已冻结模型表，请求路径零联网探测，不把未知模型默认当最新全能模型 |
| FN03 | `authorizeManagedTools` → 同线路径沿用 `fixedtools.Inspect`；跨线路径或已解码请求可调 `fixedtools.InspectCanonical` | 保留现有价册 Redis 读取、权限校验与 `ready` 回调顺序，绝不先发请求再补授权；同名客户端函数不触发固定工具计价 |
| FN04 | `prepareManagedTools`／双次 `fixedtools.Filter` → 跨线路径改为单次 `fixedtools.FilterCanonical(req, defaults, effectiveRemoved)` | 基于只读 `s.requestedTools` 与当前选定目标 `ToolPolicy` 局部计算 `effectiveRemoved`（修复 `managed_text_execution.go:489` 浅拷贝 `removedTools` map 污染备目标问题）；显式 `false` 写入防止供应商默认重开 |
| FN05 | `prepareManagedSelectedRequest` → 当 `clientProtocol != target.WireFormat` 时转调 `prepareManagedCanonicalSelectedRequest(ctx, s, effective)` | 从缓存只读 `baseCanonicalRequest` 派生尝试副本、替换目标 `UpstreamModel`、执行 `FilterCanonical` → `ValidateCanonicalTarget` → `PrepareCanonical`；拒绝时将 `canonical.RejectionError` 接入 `managedSafeProtocolDetail` 输出脱敏 `log.Warnf`（同时补齐 `2.0.94` `managed_execution.go:774` `vendor.Prepare` 失败未打字段日志的遗漏），并经 `managedPublicError` 返回 `400 invalid_request_error` + `x-should-retry: false` + `x-request-id` |
| FN06 | `managedProtocolProfile.PrepareRequest` → 保留非文本操作与同线旁路；跨线文本路径不再经此函数调旧字节转换器 | 旧 Responses→Chat、Messages→Chat 的中间 JSON、`sjson` 桥接字段与 `StripClaudeInternalMessageFields` 退出新跨线主路径；客户端 `IncludeUsage` 偏好与上游强制计费用量请求分离 |
| FN07 | `ManagedAdapter.Prepare` → 新增 `PrepareCanonical`，复用路径与鉴权头设置，正文由 `EncodeCanonicalRequest` 一次生成 | 通用 Chat 出口直接编码 wire DTO（流式自动带 `stream_options.include_usage:true`，Qwen 兼容目标直接调用 `qwenCompatibleChatPolicy` 零二次 `sjson`）；Qwen/Gemini 直接从 `canonical.Request` 构造原生 DTO |
| FN08 | `dispatchManagedPreparedRequest`、`prepareManagedExecution`、`dispatchManagedRouter` → 保持唯一发送与事实登记顺序 | 在最终 wire bytes 确定后计算 `OutboundBodyDigest`、`s.requestText` 及 `s.cacheMode`（配合 `H3` 保留百炼兼容 `messages[].content[].cache_control`，确保 `s.cacheMode` 准确置 `explicit`） |

建议的请求与固定工具接口签名（F02 / F03 / F05 / F11）：

```go
// pkg/ai/fixedtools/canonical.go（独立新文件，不改动 request.go 旧字节入口）
func InspectCanonical(req canonical.Request, defaults []Tool) (map[Tool]bool, error)
func FilterCanonical(req canonical.Request, defaults []Tool, removed map[Tool]bool) canonical.Request

// ai-proxy/provider：客户端 wire 解码与供应商目标能力校验／编码，纯内存无网络操作。
type WireFormat string // "chat_completions" | "openai_responses" | "anthropic_messages" | "dashscope_text" | "dashscope_multimodal" | "gemini_generate_content"

type CanonicalTarget struct {
	WireFormat                     WireFormat
	Supplier                       string
	Model                          string
	APIVersion                     string
	Streaming                      bool
	SupportsDeveloperRole          bool
	SupportsStore                  bool  // 仅 OpenAI/Azure 原生为 true，替代 2.0.94 OmitStore
	SupportsPromptCacheKey         bool  // 是否保留 prompt_cache_key / prompt_cache_retention / prompt_cache_options
	SupportsContentCacheControl    bool  // 百炼 Qwen 兼容等保留 messages[].content[].cache_control（H3）
	NormalizeEmptyAssistantContent bool  // Qwen 兼容/原生将无文本 assistant 的 content:null 归一为 ""
	AcceptedLimitScopes            uint8
	SupportsCompletionTokens       bool
	SupportsThinking               bool
	SupportsAdaptiveThinking       bool
	SupportsPreserveThinking       bool  // Qwen 兼容写 JSON 顶层 preserve_thinking，DashScope 原生写 parameters.preserve_thinking
	ForbidsForcedToolThink         bool
	IncrementalOutputMode          uint8 // Auto | ForceTrue | ForceFalse
	SupportsStrictSchema           bool
	SupportsURLImages              bool  // Gemini 托管路径固定 false
	AllowedImageDetails            []canonical.ImageDetail
	QwenEnableSearchDefault        bool
	QwenLongFileIDs                []string
	GeminiSafetySettings           map[string]string
	GeminiThinkingBudget           int64
}

// 单一冻结策略：统一声明 Qwen OpenAI 兼容模式字段规则（保留 content[].cache_control、仅剥离 tools/messages 外层 cache_control
// 与 store/prompt_cache_*/tool.name、developer->system、空 assistant content:"" 及顶层 preserve_thinking 判定），
// 供跨线 EncodeCanonicalRequest 与同线 sanitizeQwenCompatibleChatRequest 共用，杜绝 B03 双轨漂移。
func qwenCompatibleChatPolicy(mappedModel string) qwenChatCompatPolicy

func DecodeCanonicalRequest(protocol canonical.Protocol, body []byte) (canonical.Request, error)
func ValidateCanonicalTarget(request canonical.Request, target CanonicalTarget) error
func EncodeCanonicalRequest(request canonical.Request, target CanonicalTarget) ([]byte, error)

func (a *ManagedAdapter) PrepareCanonical(ctx wrapper.HttpContext, request canonical.Request,
	target CanonicalTarget, headers http.Header, credential string) ([]byte, error)
```

各协议边界转换要点：

| 客户端／供应商模块 | 实施要点 |
| --- | --- |
| `decodeResponsesCanonical`（源自 `responses.go`） | 直接解析为有序 `Item`/`Part`；继承 `2.0.94` 无状态 Agent 字段白名单（`truncation`、`include`、`service_tier`、`safety_identifier`、`max_tool_calls`、`top_logprobs`、`context_management`、`client_metadata`、`text.verbosity`、`reasoning.{summary,generate_summary,context}`、`stream_options.reasoning_summary_delivery`、`moderation` 及消息 `id`/`status`/`phase`）、`previous_response_id`/`conversation`/`background`/`tool_choice` 的 `null`/`""` 放行，以及 `assistant.content: []`（同轮含 `reasoning`/`function_call`）和 `function_call_output.output: []` 归一 `""`；**落实 `H1`**：`prompt: null` 忽略，非 `null` 的 `prompt` 严格返回 `canonical.RejectionError{Code:"unsupported_stateful_reference", Field:"prompt"}` |
| `decodeMessagesCanonical`（源自 `claude_to_openai.go` / `claude.go`） | 固定 `2023-06-01` 输入合同并兼容 `thinking.type:"adaptive"` + `output_config.effort`、`stripCchFromBillingHeader`（`claude_to_openai.go:308,1117`）及顶层 `Metadata`/`ContextManagement`/`Speed`/`CacheControl`（`claude.go:249-252`）；**落实 `H2`**：校验 `claudeTool.Type`（`claude.go:32`，仅 `""`/`"custom"` 走普通函数、已登记工具走 `fixedtools`，`bash_*`/`text_editor_*`/`computer_*`/`tool_search_*` 前置 `400 unsupported_tool_type`）；保留 `tool_result` 空内容置 `""` 与含 `image` 块解析，校验 `messages[].role`（AN02）、`tool_result` 顺序（AN08）、`tools→system→messages` 缓存序及 Thinking 禁标 `cache_control`（AN05）；工具 `input_schema` 与 `tool_use.input` 用 `json.RawMessage` 保大整数精度，补齐 `tools[].strict`、`tools[].cache_control` 与 `image.cache_control`（`claude_to_openai.go:1142`） |
| `decodeChatCanonical` / `encodeChatCanonicalRequest` | 使用独立强类型 wire DTO（绝不修改或删除被 12 个非托管 provider 引用的旧 `chatCompletionRequest`）；补齐 `stop` string/`<=4` string 数组联合解码、指针标量保显式 `0`、Messages 含图 `tool_result` 转伴随 `role:"user"` 图像消息；对 Qwen 兼容目标复用 `qwenCompatibleChatPolicy`（保留 `messages[].content[].cache_control`、不写 `store`/`prompt_cache_*`/`tools[].cache_control`/`messages[].cache_control`/`tool.name`、空 assistant 写 `content:""`、按模型写 JSON **顶层** `preserve_thinking: true`） |
| `encodeQwenCanonicalRequest`（`canonical_qwen.go`） | 直接构造 `qwenTextGenRequest`（全采样浮点/种子指针保 `Temperature:0`/`PresencePenalty:0`/`Seed:0`）；按 `WireDashScopeText`/`WireDashScopeMultimodal` 决定消息内容形状，**`dashscope_text` 前置 `400` 拦截一切图像块（含 Messages `tool_result` 图像）**，而 `dashscope_multimodal` 支持伴随 `user` 图像消息；继承 `2.0.94` `enable_thinking` + 强制 `tool_choice` 冲突拒绝、`2.0.91` `IncrementalOutput`、原生 `parameters.preserve_thinking`、`top_p == 1.0 → 0.999999`（`qwen.go:406`）及 `qwen-long` `fileid://` 切片插入 |
| `encodeGeminiCanonicalRequest`（P4 `canonical_gemini.go`） | 合并全部指令段至 `systemInstruction.parts`；完整编码历史 assistant `functionCall`（含 `id`、`args` `RawMessage`、`thoughtSignature`）与 user `functionResponse`（按 `call_id` 恢复函数名，结构化保留 `is_error`，含图 `tool_result` 按 Data URL 伴随多模态处理）；补齐 `maxOutputTokens`、浮点 `presencePenalty`/`frequencyPenalty`、`stopSequences`、`seed`、`toolConfig.functionCallingConfig` 与 `responseMimeType`/`responseSchema`；远程 `http(s)://` 图像 URL 前置拒绝 |

### 响应、流式、异常部分响应与类型化安全投影（FN09—FN20）

| 编号 | 当前函数 → 定稿改法 | 关键行为与合同边界 |
| --- | --- | --- |
| FN09 | `convertManagedSupplierResponse` & `projectManagedResponse` → 跨线路径改为 `DecodeCanonicalResponse` → `ProjectCanonical` → `EncodeCanonicalClientResponse` | 原始 HTTP 状态、headers、body 摘要与 `AttemptOutcome` 先行固定；Gemini 无 candidate `promptFeedback.blockReason` 按 `downstream-responses.md:80-83` 分类为不可重试的 `FailurePolicy` 输入拦截，与 candidate 输出过滤严格区分 |
| FN10 | `qwenProvider.buildChatCompletionResponse`／`buildChatCompletionStreamingResponse`、Gemini `buildChatCompletionResponse`／`buildChatCompletionStreamResponse` | 抽出原生 DTO → `canonical.Response`/`canonical.Event` 纯函数与独立状态机（Qwen 差分与 `qwenPushedIncrementalToolCalls` 去重全部迁出 `wrapper.HttpContext`；Gemini `thought:true` 进 `Reasoning` 而非可见 `Content`）；旧字节方法改为薄包装 |
| FN11 | `managedRouterSupplierStream.push` → 跨线路径直接产出 `canonical.Event`，移除“删 usage→编原生→编 Chat→解 Chat→删 usage”往返且不再串联 `r.chat` | 同一完整原始 SSE 事件先交原始 observer，再交 `CanonicalEventDecoder`；**在原始供应商流观测器内补齐有界 `managedEstimateTextBytes` 文本累积、原始 `thinking` 布尔位观测、未报告 usage 清零门控及 `ReadSupplierUsage`（含 Gemini GE02 与 Moonshot `choices[0].usage`）** |
| FN12 | `managedChatStream.observeEvent`、`managedQwenDocumentObservation`、`managedGoogleObservation`、`managedMoonshotObservation`（位于 `managed_supplier_google.go`） | 保持独立原始事实职责：精确 128 位十进制整数校验（`big.Int`）、provider error、模型冲突、百炼 `request_id`、`thinking_mode`/`cache_read_mode` 与终态判定绝不依赖内容转换器 |
| FN13 | `managedSSEDecoder.push/finish` → 复用既有 framing；新增 `CanonicalEventDecoder.Decode/End` 处理完整事件 payload | 保持 `MaxEnvelopeBytes` 行/事件预算、BOM、CR/LF/CRLF、多 `data:` 行与注释保活实时推进（SE01）；未知扩展事件按协议规则平稳忽略或登记，损坏必需事件报错 |
| FN14 | `projectManagedRouterChunk`、`projectConvertedChatEvent`、`appendConvertedChat`、`appendManagedRouterError` → 跨线路径切至 `CanonicalStreamProjection` + `CanonicalStreamWriter` | 内容增量实时投影写出；`EventChoiceFinish` 暂存规范 `FinishReason`，待主编排核实原始协议终态后调 `Projection.Finish` → `Writer.Finish`；中途错误调 `Projection.Fail` → `Writer.Fail`（保留已发前缀并输出带 `incomplete` items 的 `response.failed` 或协议对应错误帧，绝不补发成功终态） |
| FN15 | `ConvertChatCompletionResponseToResponses`、`ClaudeToOpenAIConverter.ConvertOpenAIResponseToClaude` | 新主路径使用 `EncodeCanonicalClientResponse`（确保 `refusal` 与 `incomplete` 消息同样拥有非空公开 `id`，满足 `RC-04`；Chat 保留 tool message `content:null`）；旧导出函数保留兼容包装 |
| FN16 | `ChatCompletionToResponsesStreamConverter.Convert/Fail`、`ClaudeToOpenAIConverter.ConvertOpenAIStreamResponseToClaude` | 状态机输入改为已投影的 `clientresponse.CanonicalEvent`，由 `CanonicalStreamWriter` 独占管理 Responses `sequence_number`/`output_index` 与 Messages `content_block` 串行开闭及 `signature_delta`；writer 绝不自造资源 ID 或访问 Redis |
| FN17 | `clientresponse.Project`、`StreamProjection.Append` → 在独立新文件 `pkg/ai/clientresponse/canonical.go` 新增 `ProjectCanonical` 与 `CanonicalStreamProjection` | 显式绑定已冻结 `Policy.Profile`（完整执行 8 组合合同：Qwen `C04/C05/R04`、Qwen Messages `M04` `message_start` 裁剪、OpenAI 503 `E04`）及原字节提取的 `Policy.RequestFields` 回显；旧字节入口原封保留服务同线路径与 10 个兄弟插件 |
| FN18 | `ResourceAliases` → 新增 typed 槽位身份分配方法，复用同一 `values`/`records` 表 | 实现 **B02 带盐局部 origin key**（`<salt>:item:<choice>:<item>` / `<salt>:call:<choice>:<tool>`），确保空源 ID 槽位同流稳定、正常落库供 Turn 2 MGET 命中、且跨轮不与 `Seed()` 碰撞；顶层缺 `Response.ID` 仍传裸 `policy.RequestID` |
| FN19 | `restoreManagedResourceReferences`、`persistManagedResourceAliases`、`saveManagedRouterResources`、`managedRouterResourceTail`、`finishManagedRouterJSON`、`finishManagedRouter` | 严格执行 **B01 双支合同**（缓冲未发头写失败返 `503` + `DeliveryState="failed"`；Router 流式暂缓终态等待回调，写失败记 `resource_reference_write_failed` 后仍注入 `response.completed` 并保 `DeliveryState="succeeded"`），并保持客户端在 alias ack 前提前关闭时的单笔 `cancelled` 销售幂等（`downstream-responses.md:126-129`） |
| FN20 | `publicPartialResponse`、`publicSupplierPartialStream`、`managedProtocolConversionObject`、`managedProtocolConversionInput`、`managedProtocolRestoreUsage`、`managedSupplierConversionInput` | 将缓冲异常部分响应（`managed_public_partial.go` / `managed_public_supplier_partial.go`）同步迁至 `CanonicalEventDecoder` + `Projection.Fail` + `Writer.Fail`，随后将 `managedProtocolConversion*` / `managedSupplierConversionInput` 从全部跨线文本路径彻底移除 |

建议的类型化输出与投影接口签名（F02 / F03 / F07 / F08）：

```go
// ai-proxy/provider：只解协议内容，原始计费事实由主编排独立观测。
func DecodeCanonicalResponse(target CanonicalTarget, body []byte) (canonical.Response, error)
func NewCanonicalEventDecoder(target CanonicalTarget) (CanonicalEventDecoder, error)

type CanonicalEventDecoder interface {
	Decode(name string, payload []byte, emit func(canonical.Event) error) error
	End() error
}

// pkg/ai/clientresponse/canonical.go（独立新文件，携带已筛选白名单内容、Profile 视图与带盐公开身份）
type CanonicalResponse struct {
	Protocol         canonical.Protocol
	Profile          Profile
	PublicModel      string
	PublicID         string
	CreatedAt        int64
	ServiceTier      string
	Choices          []ProjectedChoice
	EchoFields       map[string]json.RawMessage // 直接取自 Policy.RequestFields 原字节，避免重序列化损精度
	WireUsage        json.RawMessage            // 经 Usage.wireProfile(protocol, profile) 编码
	IncompleteReason string
	Error            json.RawMessage
}

type CanonicalEvent struct {
	Protocol     canonical.Protocol
	Profile      Profile
	Event        canonical.Event
	PublicID     string
	PublicItemID string
	PublicCallID string
	PublicModel  string
	CreatedAt    int64
	ServiceTier  string
	EchoFields   map[string]json.RawMessage
	StartUsage   json.RawMessage // Messages message_start 专用（Qwen profile 按 M04 裁剪）
	FinalUsage   json.RawMessage // Chat include_usage 终帧 / Messages message_delta / Responses 终态专用
	FailureBody  json.RawMessage
}

func ProjectCanonical(policy Policy, response canonical.Response, usage Usage) (CanonicalResponse, error)

func NewCanonicalStreamProjection(policy Policy) *CanonicalStreamProjection
func (s *CanonicalStreamProjection) Project(event canonical.Event, usage Usage) ([]CanonicalEvent, error)
func (s *CanonicalStreamProjection) Finish(finish canonical.FinishReason, usage Usage) ([]CanonicalEvent, error)
func (s *CanonicalStreamProjection) Fail(failure Failure, usage Usage) ([]CanonicalEvent, error)

// 补齐 Gemini（遵循 GE02）与 Moonshot（choices[0].usage）的原始展示用量提取
func ReadSupplierUsage(body []byte, format string, stream bool) Usage

// ai-proxy/provider：writer 仅接收已完成安全投影的结果，显式区分增量写出、正常闭合与失败闭合。
func EncodeCanonicalClientResponse(response clientresponse.CanonicalResponse) ([]byte, error)
func NewCanonicalStreamWriter(protocol canonical.Protocol) (*CanonicalStreamWriter, error)
func (w *CanonicalStreamWriter) Write(event clientresponse.CanonicalEvent) ([]byte, error)
func (w *CanonicalStreamWriter) Finish(events []clientresponse.CanonicalEvent) ([]byte, error)
func (w *CanonicalStreamWriter) Fail(events []clientresponse.CanonicalEvent) ([]byte, error)
```

### 已确认边界口径与 `behavior-deltas.md` 核心清单（P0 定稿基线）

每条映射记录为 `source field → canonical field → target field`，结果标签固定四类：`exact`（等价表达）、`compatible`（平台明确批准并登记的兼容映射/降级）、`reject`（无等价或未开放，发送前本地 `400` 拒绝）、`native`（同线协议原样透传）。以下为对照最新 `abc7a34a`（`2.0.94`）全链路核实并经用户拍板确认的核心旧→新行为差异：

| 条目 | `2.0.94` 现网行为（含已修项与残留缺陷） | v4 定稿行为与标签 | 依据规则／测试 |
| --- | --- | --- | --- |
| 采样显式零值与浮点罚项 | `2.0.94` 已将 `qwen.go:870,874`（`PresencePenalty`/`Temperature`）改为 `*float64`，但 `claude.go:243-244`、`model.go:68`、`qwen.go:872,875`（`Seed`/`TopP`）、`gemini.go:353` 仍用值类型+`omitempty` 致 Messages `temperature:0`/`top_p:0` 与 DashScope `seed:0` 丢失，`gemini.go:361` 仍用 `int64` 截断浮点 penalties | **exact**（缺陷根治）：全链路 `Optional[float64]`/`Optional[int64]` + wire 指针标量，完整保留显式 `0` 与小数精度 | OA03、AN02／T01、T04 |
| Chat `stop` 单字符串与数组边界 | `model.go:63` `Stop []string` 导致合法单串 `"stop":"\n"` 转 Qwen/Gemini 反序列化失败 | **exact / reject**（缺陷修复）：支持单串或 `<=4` 项字符串数组；超 4 项、混合类型或非法元素在解码边界明确 `400` 拒绝 | OA03／T04 |
| `max_tokens: 0` 与 `max_output_tokens: 0` | 因 `omitempty` / `>0` 被静默丢弃，导致缓存预热请求实际触发上游生成并产生费用 | **reject (400)**：跨协议目标无零生成预热等价能力时前置明确拒绝 | AN02、R03／T03 |
| Gemini 输出上限、停止词、随机种子、工具选择与结构化输出 | `gemini.go:428` 丢弃 `MaxCompletionTokens`，且完全忽略 `Stop`、`Seed`、`ToolChoice`、`ResponseFormat` | **exact / reject**（缺陷修复）：映射 `maxOutputTokens`、`stopSequences`、`seed`、`toolConfig.functionCallingConfig`、`responseMimeType`/`responseSchema`；模型/模式不支持组合前置 `400` 拒绝 | OA02、R02、R04、GE01／T03、T04、T05、T19 |
| DashScope Token 预算与强制工具冲突 | `2.0.94` 已在 `qwen.go:447-454,1261-1277` 修复 `enable_thinking` + 强制 `tool_choice` 冲突拒绝；但 `getMaxTokens()` 仍一律写 `parameters.max_tokens` | **exact / reject**：完整继承强制工具冲突 `400` 拒绝；按冻结 `CanonicalTarget.SupportsCompletionTokens` 区分 `max_tokens` 与 `max_completion_tokens` | OA02、DS01、DS02、R02、R04／T03、T05 |
| **`H2`** `claudeTool.Type`、`tool_result.is_error` 与多模态工具结果 | `2.0.94`（`claude_to_openai.go:228-278`、`claude_to_openai_test.go:1742`）将 Messages 含 `image` 的 `tool_result` 转为伴随 `role:"user"` 图像消息，但未拦截发往纯文本 `dashscope_text` 且 `claude_to_openai.go:318-328` 未校验 `claudeTool.Type`（`claude.go:32`）；`Responses` `function_call_output` 含图在 `responses.go:542` 报 `400` | **compatible + reject**（已拍板）：① Messages 含图 `tool_result` → 视觉目标（`Chat`/`dashscope_multimodal`/`Gemini`）继承伴随 `role:"user"` 图像消息（`compatible`），→ 纯文本 `dashscope_text` 或含文件/文档块前置 `400 reject`（0 发送），Responses `function_call_output` 含图保持 `400 reject`；② `claudeTool.Type` 仅 `""`/`"custom"` 走普通函数、已登记工具走 `fixedtools`，`bash_*`/`text_editor_*`/`computer_*`/`tool_search_*` 前置 `400 unsupported_tool_type`；③ `is_error:true → Chat/DashScope` 登记为 `compatible`（保留错误文本，Gemini 结构化保留） | OA06、AN08／T05、T08 |
| **`H1`** Responses 无状态 Agent 元字段、`null`/`""`、`prompt` 与多轮不透明 `reasoning` | `2.0.94` 放行 `truncation`/`include`/`service_tier`/`safety_identifier`/`max_tool_calls`/`top_logprobs`/`context_management`/`client_metadata`/`moderation`、`null`/`""` 引用、非 OpenAI `OmitStore` 并静默跳过加密/摘要 `reasoning`（含 `summary:[]`），但 `responses.go:238`（及 `responses_agent_compat_test.go:23`）误把非空 `prompt` 静默忽略 | **compatible + reject**（已拍板）：完整继承无状态元字段、`moderation`（`null`/`false`/`"auto"`）、`top_logprobs` 忽略、`null`/`""` 放行、`assistant.content:[]`/`output:[] → ""`、非 OpenAI `SupportsStore=false`、加密/摘要 `reasoning` 跨线跳过（仅裸 `{"type":"reasoning"}` 报 `400`）及回程 SSE 严守 `R05`（`D1=B1`）；**`prompt: null` 忽略，非 `null` 的 `prompt` 严格报 `400 unsupported_stateful_reference`（`field="prompt"`，P1 同步更新 `responses_agent_compat_test.go:23`）** | OA12、OA13／T01、T12 |
| Messages `2023-06-01` 的 `adaptive` + `output_config.effort` 与 `cch=` 剥离 | `2.0.94`（`claude_to_openai.go:380-393`、`managed_protocol.go:215`）将 `adaptive` + `output_config.effort` 映射为 `low`/`medium`/`high`（缺省 `"medium"`）并在 DashScope 置 `enable_thinking:true`；`:308,1117` 剥离 `; cch=...` | **compatible**（已拍板）：固定 `2023-06-01` 头，完整继承 `adaptive` + `output_config.effort` 精确映射与 `stripCchFromBillingHeader` | AN01、AN03／T10、T11 |
| **`H3`** 百炼 Qwen 兼容 `cache_control`、Messages 缓存断点与 Schema 精度 | `2.0.94` `qwen.go:1214-1222`（及 `qwen_test.go:593`）在兼容模式误删 `messages[].content[].cache_control` 致百炼显式缓存失效且 `managed_execution.go:886` `s.cacheMode` 误判 `implicit`（而原生 `qwen.go:1328` 保留）；`claude_to_openai.go:1142` 图像漏拷 `CacheControl`，`claudeTool` 漏 `Strict` 且用 `map[string]interface{}` | **exact + compatible + reject**（已拍板）：① **P1 修复 `H3`**：经单一策略 `qwenCompatibleChatPolicy` 保留 `messages[].content[].cache_control`（仅删 `tools[]` 与消息外层 `cache_control`），同步修正 `qwen.go:1214-1222` 与 `qwen_test.go:593` 恢复 `s.cacheMode = explicit`；② 补齐图像/工具 `CacheControl`、`Strict` 三态与 `json.RawMessage` Schema，校验 `tools→system→messages` 序、长 TTL 在前、Thinking 禁标 `cache_control` | OA04、OA08、AN05、AN12、DS04／T05、T07、T10、T24 |
| Qwen `top_p` 上界、图像 `detail: "original"` 与远程图像 URL | `qwen.go:406` 将 `top_p == 1.0` 钳制为 `0.999999`；`dashscope_text` 未前置拦截图像块；托管 Gemini 把 `"https://..."` 塞进 `inlineData.data` | **exact + compatible + reject**（已拍板）：`top_p == 1.0 → 0.999999` 保留 `compatible`（`<0`/`>1` `400`）；IR 纳入 `"original"`（OA09）按 `AllowedImageDetails` 校验；`dashscope_text` 任何图像与托管 Gemini 远程 `http(s)://` 图像 URL 均前置 `400` 拒绝 | OA03、OA09、AN11、GE01、P05／T04、T09、T19 |
| Gemini 多段 `system`、二轮工具历史与 `thought` 分离 | 多 `system` 后项覆盖前项；丢历史 `ToolCalls`、原样发 `role:"tool"` 致 400；`thought:true` 拼入可见 `Content` | **exact / reject**（缺陷修复）：多段指令按序合并；完整编码双向 `functionCall`/`functionResponse`；`thought:true` 归入 `Reasoning`、`thoughtSignature` 带 Google 归属 | GE01、R06／T02、T12、T19 |
| 本地公开文本拒绝包络与脱敏日志 | `2.0.94`（`managed_response.go:76-156`、`managed_protocol.go:89-132`）输出 `invalid_request_error` + `x-should-retry: false` + `x-request-id` 与脱敏 `code/field` 日志（`vendor.Prepare` 分支漏字段日志） | **exact**（契约继承与补齐）：零改动 `pkg/ai/clientresponse`，`canonical.RejectionError` 统一接入 `managedSafeProtocolDetail` 覆盖协议解码、目标校验与供应商编码全阶段日志，严守媒体/内部 `managed_execution_error` 隔离 | E06、U08／T21、A07 |

## 协议与功能覆盖矩阵

| 范围 ID | 客户端与实际出口 | 运行模式和覆盖要求 |
| --- | --- | --- |
| C01 | Chat／Responses／Messages → 通用 Chat 兼容出口 | 三种客户端各 JSON/SSE，6 个基本格；`openai_chat → chat_completions` 同线格走既有旁路（Qwen 兼容经 `qwenCompatibleChatPolicy` 与跨线对齐），其余走 IR |
| C02 | 三种客户端 → DashScope text | 6 个基本格；纯文本、多轮并行函数、推理和结构化输出；入站含任何图像（含多模态 `tool_result`）时明确 `400` 拒绝 |
| C03 | 三种客户端 → DashScope multimodal 的文本生成 | 6 个基本格；图文混排、Data URL/URL、Messages 伴随图像 `tool_result`、函数及模型能力按支持清单取样 |
| C04 | 三种客户端 → Gemini `generateContent`/`streamGenerateContent` | P4 的 6 个基本格；含工具声明、二轮 `functionCall`/`functionResponse` 真实出站、Data URL 图像、远程图像 URL `400` 拒绝与 `promptFeedback` 拦截；隔离 Interactions |
| C05 | Qwen 原生经逻辑 `openai_chat` 入口、Moonshot 嵌套 `choices[0].usage` | 各补齐 3 客户端 × JSON/SSE 共 6 格；验证 `NativeQwen()` 跨线启用谓词与 Moonshot 非流式／流式双形态 |
| C06 | 原生 Responses／Messages／DashScope 同线协议路径 | JSON/SSE；分别验证 `auto` 的 8 组合公开 `ResponseProfile` 与 `passthrough` 合同，未知合法原生字段原样保留 |
| C07 | 未开放的 Chat→Responses、Chat→Messages、Responses↔Messages、DashScope→其他客户端方向 | 本地保持配置拒绝；供应商原生响应转回原客户端不等于开放反向请求配置 |
| C08 | embeddings／retrieval／FIM／媒体（含 `2.0.93` `visual_input` 及媒体/内部 `managed_execution_error`）；全部共享包外部消费者插件 | 完整回归与编译验证；新 canonical 包与 typed 入口不改变其协议、发送方式、计费维度或 `.wasm` 行为 |

## 流式状态、五重终态与原始事实边界

复用 `managedSSEDecoder` 处理任意网络分片、BOM、CR/LF/CRLF、多 `data:` 行、注释保活及完整事件划分（[SE01](../2026-11-18-canonical-ir-official-api-research.md#se01)）。每次上游尝试持有独立的 `CanonicalEventDecoder`、`CanonicalStreamProjection` 与 `CanonicalStreamWriter`，重试或 fallback 绝不复用前次尝试的内容状态，亦不读写 `wrapper.HttpContext` 临时键。

原始观测继续直接读取上游原始 bytes、HTTP 状态和终止证据，产出 `executionfacts.Usage`、固定工具测量、`thinking_mode`、`cache_read_mode`、`cache_write_inapplicable` 及 `AttemptOutcome`。精确计数坚持 128 位十进制字符串与 `big.Int` 校验，绝不经 Go `int` 或 `float64` 中转；累计流式 usage 覆盖更新而非逐片累加，缺失项保持 `missing` 而非填零。当原始流 `Usage.Status == "missing"` 时，由原始流观测器自身维护的有界 `managedEstimateTextBytes`（1 MiB 上限）供给 `availableManagedUsage`，与内容 codec 解耦。

将**生成结束、原始协议终态、传输完整、资源持久化、公开完成**严格拆为五个独立判断，不共用单一 `done` 布尔值：

| 供应商 wire 终态／异常 | 规范结束与公开行为 |
| --- | --- |
| Chat `finish_reason` + `[DONE]` | `EventChoiceFinish` 记录生成原因；核实 `[DONE]` 与完整 framing 后才调 `Finish` 发布公开终态；`include_usage:true` 时仅在终结前输出一次 `choices:[]` 已知用量帧 |
| DashScope 最后原生结果 | 以非空且非 `"null"` 的原生 `finish_reason` 与完整 framing 判断，不要求上游发 `[DONE]`；末帧若同时含文本/工具增量与 `finish_reason`，先发内容增量再发完成事件 |
| Responses `completed`／`incomplete`／`failed` | 保留各自业务状态；`done` 快照不重复追加已发 delta；失败流经 `Writer.Fail` 输出 `response.failed` 并把已开条目置为 `status:"incomplete"` |
| Messages `message_delta`／`message_stop` | `stop_reason`（及真实 `stop_sequence`）与 `message_stop` 分开；`qwen` profile 按 `M04` 裁剪 `message_start.usage`；`ping` 不改变终态，`pause_turn` 等不伪装成 `end_turn` |
| Gemini `candidate.finishReason` 与 `promptFeedback` | 无 candidate 且带 `promptFeedback.blockReason` 判为不可重试 `FailurePolicy`（`downstream-responses.md:80-83`）；各 candidate 独立跟踪 `STOP`、上限、安全过滤与未知原因（GE04） |
| 资源别名 Redis 持久化（B01 双支） | 缓冲未发头路径写失败转 `503` 且不公开完成；Router 增量流式暂缓终态块等待 Redis 回调，若回调失败记 `resource_reference_write_failed` 后仍交付已验证终态并保 `DeliveryState="succeeded"` |

## 依赖与交付顺序

| 阶段 | 项目／交付物 | 前置依赖 | 完成条件 |
| --- | --- | --- | --- |
| P0 | `plugin-server`：基于 `abc7a34a` 建立隔离双 worktree、落盘 `manifest.json` 与 `behavior-deltas.md`、采集基线 B 基准回执 | 本 v4 方案定稿与固定 `benchstat` 就绪 | 冻结基线 SHA（`abc7a34a` / `2.0.94`）、API revision、模型能力表、夹具、8 组合 Profile 期望与 B 基准原始样本 |
| P1 | `pkg/ai/canonical`、`pkg/ai/fixedtools/canonical.go`、三个客户端 request decoder、Chat／两类 DashScope request encoder、`qwenCompatibleChatPolicy` 收口与 `H1–H3` 修正 | P0 语义合同 | C01—C03/C05 请求组合、显式零值、`stop` 联合类型、`H1–H3`、同线/跨线 Qwen 兼容一致性、固定工具单次过滤与混合 fallback 隔离全部通过 |
| P2 | 供应商普通 Response decoder、`clientresponse/canonical.go` 非流式投影（含带盐 alias 与 8 组合 Profile）、客户端 writer 及缓冲异常部分响应迁移 | P1 公共类型 | 非流式转发、异常部分响应与公开投影保真；B01 缓冲 `503` 合同、B02 二轮回放与 `2.0.92–2.0.94` 计量维度全部通过 |
| P3 | 规范 `Event`、Chat/Qwen per-attempt 增量解码、`CanonicalStreamProjection`、`CanonicalStreamWriter`（含 `Finish`/`Fail`）及 Router 流式编排 | P2、既有终态与 Issue #12 合同 | 任意分片、并行函数、增量工具去重、缺 usage 有界估算及 B01 Router 流式合同通过；新流式路径零中间 Chat SSE 与零投影再解析 |
| P4 | Gemini `generateContent` 原生双向 codec 与 Moonshot 适配迁移（含 `ReadSupplierUsage` 与 GE02） | P3 公共流式接口稳定 | C04/C05 全格打通；Gemini 二轮 `functionCall`/`functionResponse` 出站、Data URL 图像、远程 URL `400` 拒绝与 `promptFeedback` 通过；移除跨线旧桥接函数 |
| P5 | 全仓消费者回归、固定 Go 1.26.3 Wasm 构建、`.wasm` 爆炸半径实测、B vs C `benchstat` 对照与 Fuzz | P1—P4 | 11 个共享包消费插件测试全绿；`ai-proxy`（`2.0.95+`）及实测 `.wasm` 摘要变化插件精确升版并通过 `package-plugins`；性能与内存数据完整可复核 |
| P6 | `modelfusion-deploy`：VM K3S 新建隔离 clean v2 租户单路由部署、受控收件器校验、7 画像 Agent 多轮真机回归与账务闭环 | P5 固定候选包与发布窗口（协调 Higress 2.2.6+ 预案，严守 `O-03`/`O-05` 红线） | 网关实际加载 Wasm SHA256 一致；`test-ai-agent-multiturn.py` 全画像与负向合同、公开 Profile、百炼证据与账务应用闭环；旧不可变制品回退可追溯 |

### 文件级任务边界（F01—F12）

| 编号 | 文件或目录（相对 `plugins/wasm-go/`，除注明外） | 工作内容与防冲突约束 |
| --- | --- | --- |
| F01 | 新建 `pkg/ai/canonical/` | `Request`、`Item`/`Part`、`Optional[T]`、`RejectionError`、`Response`、`Event` 等纯标准库类型与局部不变量；零 `init()` 副作用 |
| F02 | 新建 `extensions/ai-proxy/provider/canonical_target.go`、`canonical_chat.go`、`canonical_responses.go`、`canonical_messages.go` | `CanonicalTarget`、`qwenCompatibleChatPolicy`、三个客户端 request decoder 与 response/stream writer（含 `Finish`/`Fail`） |
| F03 | 新建 `extensions/ai-proxy/provider/canonical_qwen.go` | 两类 DashScope 请求编码、原生响应解码与 per-attempt 流式累计/增量差分（零 `HttpContext` 状态） |
| F04 | `extensions/ai-proxy/provider/responses.go`、`claude.go`、`claude_to_openai.go`、`qwen.go`、`model.go` | 现有导出字节函数改为调用 canonical 接口的兼容包装；保留导出 `ResponsesFallbackError`、`ResponsesToChatConvertOptions`（含 `OmitStore`）及复用 `qwenCompatibleChatPolicy` 的 `sanitizeQwenCompatibleChatRequest`（修复 `H3` `qwen.go:1214-1222`）；**严禁删除被 12 个非托管 provider 文件引用的 `chatCompletionRequest`** |
| F05 | `extensions/ai-proxy/managed_execution.go`、`managed_text_execution.go`、`managed_protocol.go`、`managed_tools.go`、`managed_metering.go`、`provider/managed_adapter.go` | 接入 `clientProtocol != target.WireFormat` 延迟解码、只读 `baseCanonicalRequest` 缓存、per-attempt `FilterCanonical`、`PrepareCanonical`、`canonical.RejectionError → managedSafeProtocolDetail` 脱敏日志及 `s.cacheMode` 对齐 |
| F06 | `extensions/ai-proxy/managed_supplier.go`、`managed_supplier_google.go`、`managed_response.go`、`managed_router.go`、`managed_router_supplier_stream.go`、`managed_router_projection.go`、`managed_chat_stream.go`、`managed_public_partial.go`、`managed_public_supplier_partial.go`、`managed_public_resources.go` | 接通普通响应、异常部分响应与 Router 流式 typed 管线；补齐原始供应商流有界估算文本、`thinking` 观测与 `ReadSupplierUsage`；**完整保留 `2.0.94` `managed_response.go:76-156` 公开文本本地拒绝包络与媒体/内部 `managed_execution_error` 隔离**，严格保持 B01 双支资源持久化合同，移除跨线 `managedProtocolConversion*`/`managedSupplierConversionInput` |
| F07 | 新建 `pkg/ai/clientresponse/canonical.go`、`canonical_identity.go`（最小触碰现有文件） | `ProjectCanonical`、`CanonicalStreamProjection`（`Project`/`Finish`/`Fail`）、带本轮唯一盐值的槽位 alias 分配、`ReadSupplierUsage`；保持旧字节入口符号体稳定且零改 `local-reply.v1` 以避免扰动 10 个兄弟插件 `.wasm` |
| F08 | 新建 `extensions/ai-proxy/provider/canonical_gemini.go`；调整 `gemini.go`、`moonshot.go` | P4 迁移 Gemini 双向完整函数历史、`thought`/`thoughtSignature`、Data URL 校验与 Moonshot 响应解码 |
| F09 | `pkg/ai/canonical/*_test.go`、`pkg/ai/clientresponse/*_test.go`、`pkg/ai/fixedtools/*_test.go`、`extensions/ai-proxy/**/*_test.go` | T01—T26 单元/宿主集成测试（含 `qwen_test.go:593` `H3` 与 `responses_agent_compat_test.go:23` `H1` 同步更新）、Fuzz target 及根包 `BenchmarkProtocol(Request\|Stream)Pipeline` |
| F10 | `extensions/ai-proxy/{VERSION,option.yaml,config/config.go}`、`resources/plugins/ai-proxy/spec.yaml`、受实际 `.wasm` 变化波及的兄弟插件版本文件、`plugins/release/catalog.json` | `ai-proxy` 候选版本从 **`2.0.95+`** 起跳（同步全部 5 处版本声明）；在 P5 以 `make build-all && python3 scripts/package-plugins.py prepare` 实测 `.wasm` 摘要变化集合（1～11 个插件，非 46 个全升）按不可变制品规则递增 SemVer，并与 [Higress 2.2.6+ 同步预案](../../../docs/update-2.2.6/02-plugin-server-sync-and-release.md) 协调同文件单写窗口 |
| F11 | 新建 `pkg/ai/fixedtools/canonical.go` | `InspectCanonical`、`FilterCanonical`；零修改 `request.go` 旧字节入口以稳定 `ai-cache`/`ai-billing` `.wasm` |
| F12 | 新建 `extensions/ai-proxy/testdata/canonical/manifest.json`、`behavior-deltas.md` 及配套夹具 | 逐条绑定 36 条官方规则、8 组合 Profile、B01—B08、`2.0.94` Agent 兼容与 `H1–H3`、函数编号、测试 ID 与期望标签 |

## 测试与基准实施方案

### 测试组与明确断言标准（T01—T26）

| 测试 ID／拟新增测试名称 | 入口与覆盖范围 | 主要断言／拒绝标准 |
| --- | --- | --- |
| T01 `TestCanonicalPresenceMatrix` | 三个 request decoder；absent/null/0/false/`""`/`[]`/空 map/Agent 元字段/错误类型 | `stream:null` 保持 `400` 拒绝；`Temperature:0`/`Seed:0`、`Metadata:null`、空串精确保留；`previous_response_id`/`conversation`/`background`/`tool_choice`/`prompt` 为 `null`（及前两者 `""`）放行，**非 `null` `prompt` 报 `400 unsupported_stateful_reference`（`H1`）**；`assistant.content:[]` 与 `output:[]` 容错归一 `""`；无状态 Agent 元字段、`moderation`、`top_logprobs` 登记忽略且 `SupportsStore=false` 省略 `store`；C06 同线准入不收窄 |
| T02 `TestCanonicalInstructionOrder` | `instructions` + 多段 `system` + `developer` + `user` | IR 保留原来源与顺序；Gemini 多段 `system` 合并入 `systemInstruction.parts` 不丢前项；仅不支持 `developer` 的出口降级为 `system` |
| T03 `TestCanonicalOutputLimitScope` | 三种上限字段、两字段并存、DS01 模型能力、Messages `max_tokens:0` | Gemini 正确输出 `maxOutputTokens`（修复丢 `MaxCompletionTokens`）；DashScope 按模型能力选字段；`max_tokens:0`/`max_output_tokens:0` 跨协议前置 `400` 拒绝 |
| T04 `TestCanonicalSamplingAndStop` | `temperature`/`top_p`/`top_k`/浮点 penalties/`seed`、Chat `stop` 单串与数组 | Messages/Chat/DashScope/Gemini 全链路保留显式 `0` 与浮点 penalties（修复 `claude.go:243`、`qwen.go:872`、`gemini.go:353,361`）；Chat `stop` 单串与 `<=4` 数组等价通过，空数组/超 4 项/混合类型明确处理；Qwen `top_p == 1.0 → 0.999999` 符合 `compatible`，`<0`/`>1` `400` 拒绝 |
| T05 `TestCanonicalFunctionConstraints` | `strict` 三态、JSON Schema、`claudeTool.Type`、`auto`/`none`/`required`/`any`/named、`parallel_tool_calls` | Messages `tools[].strict` 保真；`claudeTool.Type` 仅 `""`/`"custom"` 走普通函数，`bash_*`/`text_editor_*`/`computer_*`/`tool_search_*` 前置 `400 unsupported_tool_type`（`H2`）；未传 `disable_parallel_tool_use` 不强写 `parallel_tool_calls:true`；Thinking 下强制工具前置 `400` 拒绝 |
| T06 `TestCanonicalToolAssociations` | 同名并行函数、`item_id != call_id`、跨轮调用与结果、同名固定工具与普通函数 | 关联稳定；Messages `tool_result` 晚于同轮普通文本或穿插无关消息明确 `400` 拒绝（AN08）；客户端同名普通函数不触发固定工具计量 |
| T07 `TestCanonicalArgumentRepresentations` | 请求与响应双向工具参数、Schema 常量 `9007199254740993`、流式 JSON 片段 | 字符串路径逐字保留，对象与 Schema 路径用 `json.RawMessage` 严禁经 `float64` 损大整数精度；流式片段不逐片强求完整 JSON |
| T08 `TestCanonicalToolResultSemantics` | 空结果/`nil`/`[]`、多文本块、`is_error:true`、Messages 与 Responses 多模态工具结果 | Messages 含 `image` 的 `tool_result` 在视觉 `Chat`/`dashscope_multimodal`/`Gemini` 生成伴随 `role:"user"` 图像消息（`compatible`），在纯文本 `dashscope_text` 或含文件/文档块前置 `400` 拒绝（0 发送），Responses `function_call_output` 含图保持 `400` 拒绝（`H2`）；`is_error:true → Chat/DashScope` 保留错误文本不拒发，Gemini 结构化保留 |
| T09 `TestCanonicalImageRepresentations` | URL/Data URL、Messages Base64、`detail:"original"`、`file_id`、文本出口 | 零图片下载、零 Base64 解码重编；`dashscope_text` 含图、`file_id`、不支持 `"original"` 的目标及托管 Gemini 远程 `http(s)://` URL 均前置 `400` 拒绝 |
| T10 `TestCanonicalCacheBoundaries` | OpenAI `prompt_cache_*`、Anthropic 顶层与 `tools→system→messages` `5m`/`1h`、百炼 Qwen 兼容 `H3`、多 assistant 合并 | 严格校验 `tools→system→messages` 序、长 TTL 在前、Thinking 禁标 `cache_control`（AN05）；补齐图像/工具 `cache_control`；assistant 合并断点迁移至末尾块且冲突拒绝；**对拍同线 `sanitizeQwenCompatibleChatRequest` 与跨线 `EncodeCanonicalRequest` 在 Qwen 兼容下均保留 `messages[].content[].cache_control`、剥离 `tools[]`/消息外层 `cache_control` 且 `s.cacheMode == explicit`（`H3`）** |
| T11 `TestCanonicalThinkingModes` | `enabled`/`adaptive`/`disabled`、`output_config.effort`、`budget_tokens`、`preserve_thinking`、`cch=` 剥离 | Messages `2023-06-01` 保留 `adaptive` + `output_config.effort`（`low→"low"`、`medium`/缺省→`"medium"`、`high\|max→"high"`）与 `stripCchFromBillingHeader`；显式关闭不被 `effort` 重开；`preserve_thinking` 区分 Qwen 兼容 JSON 顶层与 DashScope 原生 `parameters`（DS06） |
| T12 `TestCanonicalOpaqueOwnership` | `signature`/`signature_delta`、`redacted_thinking`、Responses `encrypted_content`/`summary:[]`、Gemini `thought`/`thoughtSignature` | 同系回放保真（含空明文带签名块不删）；Responses 跨线无明文但含 `encrypted_content` 或显式 `summary`（含 `summary:[]`）静默跳过，裸 `{"type":"reasoning"}` 报 `400`，回程 SSE 严守 `R05`；Gemini `thought:true` 不混入可见正文；跨供应商不伪造签名并保持 Messages 空正文降级合同 |
| T13 `TestCanonicalFixedToolsDecision` | `defaults`、显式 `false`、无权限、价册缺失、主备不同 `ToolPolicy` | 错误码与发送次数符合合同；单次 `FilterCanonical` 显式写 `false` 防供应商默认重开；主目标移除结果不污染 fallback 备目标 |
| T14 `TestCanonicalResponseEndings` | 完成、工具调用、长度、过滤、`refusal`、中断、未知原因、Gemini `promptFeedback` | 未知原因不默认 `stop`；`refusal` 与 `incomplete` 非流式消息具备非空公开 `id`（RC-04）；Gemini 无 candidate `promptFeedback` 编码为不可重试 `FailurePolicy` |
| T15 `TestCanonicalChatStream` | role 缺省、双索引、工具 id/name 分片、usage-only、`[DONE]`、tool `content:null` | 工具索引归属对应 choice；省略空可选字段但保留 tool `content:null`（C02）；`include_usage` 仅在验证终态前发一次已知用量帧 |
| T16 `TestCanonicalDashScopeStream` | `2.0.91` 增量（含 thinking+tools 去重）与累计双模式、末帧携内容与 finish | 显式 `incremental_output` 与 decoder 一致；增量模式抑制重复 `id`/`name` 与空 `function:{}`；累计模式在参数未就绪前不早发；零 `HttpContext` 状态键 |
| T17 `TestCanonicalMessagesStreamUsage` | `message_start`／多次 `message_delta`／`message_stop`、`signature_delta`、`deepseek` vs `qwen` Profile | 累计计数覆盖更新；`qwen` profile 下 `message_start.usage` 仅含 `input_tokens`/`output_tokens`（M04），完整缓存明细放 `message_delta` |
| T18 `TestCanonicalResponsesStreamLifecycle` | 多 output/item/content、`sequence_number`、delta/done、`completed`/`incomplete`/`failed` | 最终快照不重复追加；中途失败经 `Writer.Fail` 输出携带 `status:"incomplete"` 已累积条目的 `response.failed`；EOF 不补造完成 |
| T19 `TestCanonicalGeminiHistoryAndStream` | 二轮 `functionCall`/`functionResponse` 真实出站、无原生调用 ID、`thoughtSignature`、GE02 用量 | 二轮请求真实发出 `functionResponse` 且大整数参数无损；GE02 `promptTokenCount`/`cachedContentTokenCount`/`thoughtsTokenCount`/`toolUsePromptTokenCount` 精确映射无重复相加 |
| T20 `TestCanonicalSSEPartitionMatrix` | BOM、单 `\r`、CRLF、多 `data:`、注释、UTF-8 字符中间、JSON token 中间、固定种子随机切片、`MaxEnvelopeBytes` `B-1/B/B+1` | 任意合法分片产生完全相同的规范事件序列与公开输出；注释保活实时推进；超预算与未完帧明确报错 |
| T21 `TestCanonicalFailureProjection` | 本地请求/目标校验拒绝、HTTP 错误、缓冲部分响应（`publicPartialResponse`）、流内 error、8 组合 Profile 错误差异 | **公开文本本地拒绝严格返回 `invalid_request_error`/`permission_error`/`request_too_large` + `x-should-retry: false` + `x-request-id`（保留 `resource_reference_*` 原码、媒体/内部 `managed_execution_error` 隔离）及脱敏 `code/field` 日志（零 prompt/ID 泄露）**；`openai` HTTP 503 输出 `service_unavailable_error`（E04）；`local-reply.v1`（U08）不变 |
| T22 `TestCanonicalResourcePersistenceBoundary` | B01 缓冲 vs Router 流式写失败、B02 带盐空源 ID 二轮回放与跨轮 `Seed`、客户端在 ack 前提前关闭 | 缓冲写失败返 `503` + `failed`；Router 流式写失败记 `resource_reference_write_failed` 后仍交付 `response.completed` + `succeeded`；带盐合成 origin 保证 Turn 2 MGET 200 且 Turn 2 新输出不复用 Turn 1 ID；提前关闭仅记单笔 `cancelled` |
| T23 `TestCanonicalAttemptIsolation` | 主备异构（同线主+跨线备、不同 `ToolPolicy`）fallback／重试与交错请求 | 每次尝试的 decoder/projection/writer/alias/工具过滤完全独立；转换失败不触发二次双发；流式缺 usage 时原始流有界文本估算正常生效（不归零） |
| T24 `TestCanonicalNativeAndNonTextRegression` | C06/C07/C08、同线 vs 跨线 Qwen 兼容对拍、8 组合 `ResponseProfile`、`2.0.93–2.0.94` 维度及 11 个外部消费插件 | 未开放方向继续拒绝；同线透传未知字段保留；同线与跨线 Qwen 兼容核心字段及 `s.cacheMode` 完全一致；`visual_input` 及 `ai-cache`/`ai-billing`/`ai-history` 等全部外部消费者 `go test ./...` 通过 |
| T25 `TestCanonicalOfflineSDKConsumption` | Chat、Responses、Messages 输出夹具，经固定版本官方 OpenAI / Anthropic SDK 或真实消费者解析器离线消费 | 三类客户端协议的 JSON/SSE、并行工具及终态均可无错解析；记录固定 SDK 版本与入口 |
| T26 `FuzzCanonicalRequestBoundary` / `FuzzCanonicalSSEPartition` | `./provider` 请求解码边界；`.` 主包 SSE 分帧与 typed 流管线 | 固定种子语料回归、零 panic、零越界；合法流任意分片结果恒等；每次迭代状态完全隔离（P5 已完成双 60s Fuzz 冒烟共 `2,686,840` 次执行 0 crash，10 分钟长跑留待发布窗口按需补跑） |

### 标准验证与基准命令

所有 Go 测试、Fuzz 与 Wasm 构建必须使用与 [toolchains.json](../../plugins/release/toolchains.json) 一致的固定 Go 1.26.3 工具链（优先使用固定容器镜像 `golang:1.26.3-bookworm@sha256:3bf5b04541eb4a37fe62aa1bc9c98a1dec09db9d2e79c1d2eb54e3c9d08dbca9`，`-mod=readonly` 零改 `go.mod`/`go.sum`）：

```bash
# 基于 dev @ abc7a34a05f3cb9d1fc34d3e2c6a032696b48163 建立隔离双 worktree：
#   git worktree add --detach ../canonical-ir-baseline-b abc7a34a05f3cb9d1fc34d3e2c6a032696b48163
#   git worktree add -b feat/ai-proxy-canonical-ir ../ai-proxy-canonical-ir abc7a34a05f3cb9d1fc34d3e2c6a032696b48163
# 在各自独立 worktree 中执行：
cd "$WORKTREE_ROOT/plugins/wasm-go"
go test -mod=readonly -count=1 ./pkg/ai/...
go vet -mod=readonly ./pkg/ai/...

cd "$WORKTREE_ROOT/plugins/wasm-go/extensions/ai-proxy"
go test -mod=readonly -count=1 ./...
go vet -mod=readonly ./...
go test -mod=readonly -run '^$' -fuzz '^FuzzCanonicalRequestBoundary$' -fuzztime=60s ./provider
go test -mod=readonly -run '^$' -fuzz '^FuzzCanonicalSSEPartition$' -fuzztime=60s .

# 回归全部引用 clientresponse / fixedtools / executionfacts 的兄弟插件模块
for ext in ai-billing ai-cache ai-history ai-memory ai-quota ai-token-ratelimit cluster-key-rate-limit key-auth model-mapper model-router; do
  (cd "$WORKTREE_ROOT/plugins/wasm-go/extensions/$ext" && go test -mod=readonly -count=1 ./...)
done

# 性能基准位于 extensions/ai-proxy 根包（.），覆盖完整准备、观测、转换与公开投影链路；分别固定 GOMAXPROCS=1 与 4：
for procs in 1 4; do
  GOMAXPROCS=$procs go test -mod=readonly -run '^$' \
    -bench '^BenchmarkProtocol(Request|Stream)Pipeline$' \
    -benchmem -benchtime=1s -count=10 . > "/tmp/bench-procs${procs}.txt"
done

# 使用已离线预装并固定摘要的 benchstat 静态二进制（golang.org/x/perf v0.0.0-20261117185222-4febdb082b2c，
# SHA256: 8e60b080683bed0eca0bbf2a6341f56c3d7d82071bbb9f69e3af7dee8dc51222；容器内可只读挂载至 /usr/local/bin/benchstat）：
/home/cloudyi/go/bin/benchstat B-procs1.txt C-procs1.txt
/home/cloudyi/go/bin/benchstat B-procs4.txt C-procs4.txt

# 正式 Wasm 构建与制品爆炸半径核验（P5）：
cd "$WORKTREE_ROOT"
make test
make build-plugin PLUGIN=ai-proxy
make prepare-packages
```

基准夹具在计时器外由 `sync.Once` 确定性生成（含固定种子 `math/rand/v2.NewChaCha8` 构造不可压缩伪随机 Base64 的 `2 MiB`/`8 MiB` Data URL 大图、`1 KiB`/`32 KiB` 文本、含 `9007199254740993` 的多轮并行函数请求、64 片文本流及累计/增量推理+并行工具 SSE 流），为 `ResourceAliases` 注入确定性 ID 源以剥离 `crypto/rand` 系统调用噪声，并在 `StopTimer()` 后校验出站语义与精确 `Usage`。

验收回执统一归档于 `plugin-server/docs/checks/YYYY-MM-DD-canonical-ir/`，记录源码 SHA、夹具 SHA、`benchstat` 版本与 SHA256、原始基准样本、`ReadMemStats` 与 Wasm 线性内存页高水位、Wasm SHA256、独立受控收件记录及真实网关账务关联。每项标注 `planned`/`pass`/`fail`/`unsupported`/`not-run`/`inconclusive` 及原因，严禁将 `inconclusive`、`unsupported` 或未运行计为通过。

## 验收标准

### 架构与语义

- [x] A01：FN01—FN20 新调用链（含正常路径与 `publicPartialResponse` 异常部分响应路径）全部接通，最终经类型化公开投影后一次编码；跨线路径无中间 Chat JSON/SSE、无投影二次 JSON 解析，兼容包装不被新跨线托管路径调用；`clientProtocol == target.WireFormat` 的同线旁路保留原字节路径不被误计为失败（见 `4cb9d1b4` 及 [全量测试汇总](../checks/2026-11-19-canonical-ir/ai-proxy-test-summary.json)）。
- [x] A02：`pkg/ai/canonical` 核心零动态 `any`／空接口载荷或无约束 `Extras`，仅依赖标准库；`Optional[T]` 精确保留 absent、null 与显式 `0`/`false`/`""`/`[]`，`RejectionError` 严格仅含安全原因码与字段名；T01/T07/T12 通过。
- [x] A03：基于 `dev` @ `abc7a34a`（`2.0.94`），C01—C04 的 24 个基本格与 C05 全部 12 格（Qwen Chat + Moonshot 非流式/流式）按允许配置通过，C02/C03/C04 均具备真实二轮函数往返出站断言；C06—C08、同线/跨线 Qwen 兼容一致性及 11 个外部消费插件回归通过（见 [消费者回归与制品差异](../checks/2026-11-19-canonical-ir/c08-consumers-and-b08-wasm-diff.json)）。
- [x] A04：T01—T13 全部字段映射、36 条官方规则（含 DS05 `ResponseFormat`、DS06 顶层/参数双位置 `preserve_thinking`、OA03 `stop`、OA08/AN05/DS04 缓存、OA09 `"original"`、AN08 顺序与 `is_error`）、8 组合 `ResponseProfile`（A-P01、C04/C05、R04、M04、E04）、`2.0.94` Agent 兼容矩阵、`H1–H3` 修正及剩余现网缺陷修复均与定稿 `behavior-deltas.md` 一致，零未登记静默降级。
- [x] A05：固定工具准入、价册缺失、目标不支持与显式关闭行为符合合同；单次 `FilterCanonical` 防止供应商默认重开；主备异构 fallback 下工具移除集合按目标独立计算不漂移，同名普通函数不误计费。
- [x] A06：选定模型／销售身份／凭据先于转换固定，最终出站 model 一致，`OutboundBodyDigest`、`s.requestText` 与 `s.cacheMode`（含百炼 Qwen 兼容显式缓存 `explicit`）在最后改写后准确计算；T13/T23 发送次数符合合同，零转换失败后自动双发。
- [x] A07：同线协议透传、未知合法原生字段、`local-reply.v1`（U08 零改 `clientresponse`）、`2.0.94` 公开文本本地拒绝契约（`invalid_request_error` + `x-should-retry: false` + `x-request-id` + 脱敏 `code/field` 日志 + 媒体/内部 `managed_execution_error` 隔离）及非文本操作（含 `2.0.93` `visual_input`）不回归；托管 Gemini 远程图像 URL 前置 `400` 拒绝，资源与模态开放边界不扩大。

### 流式与账务

- [x] S01：同一语义流按整段、逐字节、UTF-8 字符中间、JSON token 中间、单 `\r`/CRLF 中间、固定种子随机切片回放，产生的规范事件序列与最终公开输出完全一致（T20 11 种切分与 T26 双 60s Fuzz `2,686,840` 次执行 0 crash，见 [Fuzz 回执](../checks/2026-11-19-canonical-ir/fuzz-60s.txt)；10 分钟长跑留待发布窗口按需补跑）。
- [x] S02：覆盖累计／增量文本与推理、`signature_delta`（AN04）、交错并行函数索引、增量工具 `id`/`name` 去重（`2.0.91`）、空增量、usage-only、注释保活实时转发及携末片内容的 finish 帧；正文在上游结束前实时推进。
- [x] S03：覆盖缺终止帧、超预算行/事件、流内 error、HTTP 错误、长度上限、内容过滤、Gemini 无 candidate `promptFeedback` 及中途断开；失败流经 `Writer.Fail` 保留前缀并输出合法失败终态（Responses 条目置 `incomplete`），绝不补造成功终态。
- [x] S04：原始计数覆盖缺失、显式零、超 32/53 位大整数（`9007199254740993`）、128 位上界与越界；`2.0.92–2.0.94` 的 `thinking_mode`、`cache_read_mode`、`cache_write_inapplicable` 及 **GE02** Gemini 分项用量精确一致，零整数截断、零重复累加、零伪造零值。
- [x] S05：每次尝试与交错请求的 decoder/projection/writer/alias 状态完全独立，Qwen 流式差分零 `HttpContext` 键读写；流式缺 usage 时原始供应商流观测器的有界 `managedEstimateTextBytes` 估算正常生效（输出估算不归零）。
- [x] S06：严格满足 **B01**（缓冲未发头 alias 写失败返 `503` + `failed`；Router 流式暂缓终态等待回调，写失败记 `resource_reference_write_failed` 后仍交付 `response.completed` + `succeeded`）、**B02**（带本轮唯一盐值的空源 ID 槽位在 Turn 2 MGET 正常恢复且跨轮不与 `Seed()` 碰撞）及客户端提前关闭单笔 `cancelled` 幂等；T21/T22/T24/T25 通过（见 [离线 SDK 回执](../checks/2026-11-19-canonical-ir/t25-sdk-consumption.json) 8/8 PASS）。

### 性能与构建

- [x] P01：在 `extensions/ai-proxy` 根包（`.`）对固定基线 B（`abc7a34a` / `2.0.94`）与方案 C 分别以 `GOMAXPROCS=1,4` 运行 `-count=10` 基准，使用固定离线预装 `/home/cloudyi/go/bin/benchstat`（`v0.0.0-20261117185222-4febdb082b2c`，SHA256 `8e60b080683bed0eca0bbf2a6341f56c3d7d82071bbb9f69e3af7dee8dc51222`）统计对照，10 项全部 `p=0.000 n=10` 显著改善：geomean `sec/op` `-55.29%` / `-55.94%`、`sec/event` `-63.52%` / `-64.63%`，`1KiB` 小文本 `-56.68%` / `-54.93%`、同线 `-10.28%` / `-11.30%`（远低于 ≤105% 门槛；见 [GOMAX=1 对照](../checks/2026-11-19-canonical-ir/benchstat-gomax1.txt) 与 [GOMAX=4 对照](../checks/2026-11-19-canonical-ir/benchstat-gomax4.txt)）。
- [x] P02：`2 MiB`/`8 MiB` Data URL 大图跨线转换的 `B/op` 分别降低 **`-85.45%` / `-84.72%`**（`165.66MiB → 24.10MiB` / `173.01MiB → 26.44MiB`）与 **`-79.99%` / `-76.08%`**（`480.20MiB → 96.10MiB` / `490.9MiB → 117.4MiB`），geomean `B/op` `-64.77%` / `-63.96%`、`allocs/op` `-59.27%` / `-59.25%`，确认消除完整中间 Chat 缓冲与 Base64 重编。
- [ ] P03：真实网关配独立受控收件器固定输出，在并发 1/4/8 下各预热后采至少 200 个有效样本，报告转换耗时、TTFT、总耗时的 p50/p95、CPU 和错误率；付费供应商小批仅作正确性与协议观察，不用少量样本宣称 p95 收益。**当前状态：真机受控 HTTP 收件器并发 1/4/8 × 200 样本 p50/p95 压测未单跑**（已提供宿主 `benchstat` 10 次对照及真机并发 3/4 批量多轮回归 [qwen-plus 回执](../checks/2026-11-19-canonical-ir/p6-e2e-qwen-plus.json) 与 [qwen-flash 回执](../checks/2026-11-19-canonical-ir/p6-e2e-qwen-flash.json)）。
- [x] P04：`pkg/ai/...`（14 PASS + 2 `[no test files]`）、`extensions/ai-proxy/...`（517 顶层 / 3,289 子测试含 wazero Wasm 实跑全绿）、11 个外部消费插件测试及 `make test`（136/136）全绿；固定 Go 1.26.3 构建 `ai-proxy 2.0.95`（Wasm `26,444,506` bytes，SHA256 `412f557985a8473ee01b0d2543687520b2a99427b0592fd83b82d4e30b312955`）及 13 项变更插件版本同步升版，55/55 正式制品校验入库通过（0 `version_conflict`）。
- [x] P05：新增路径零额外网络往返（含托管 Gemini 禁远程拉图）；跨线 JSON/SSE 的中间完整序列化与安全投影再解析经调用链审查、`benchstat` 与单遍 HTTP-call/Router 测试核对确已消除。

### 真实环境与交付

- [x] E01：按[本地测试环境与部署流程](../../../modelfusion-deploy/docs/local-test-environment.md)部署至默认 VM K3S（`modelfusion-dev` Helm rev 28，`12/12` Pod `Running`）；严守 `O-03`/`O-05` 红线，仅新建隔离 clean v2 租户与 4 条隔离 `cir-*` 路由单路由滚动验证；4 个 K8s `WasmPlugin`、`higress-gateway` Envoy `/config_dump` ECDS 与本地缓存 `.wasm` SHA256 严格一致为 `412f557985a8473ee01b0d2543687520b2a99427b0592fd83b82d4e30b312955`，`lds/rds.update_rejected=0`。
- [ ] E02：先由独立受控 HTTP 收件器逐项核对最终出站 path/header/body，再按模型真实支持矩阵做文本、多模态、二轮函数验证，并执行 [多轮 Agent 并发回归脚本](../../../modelfusion-deploy/scripts/test-ai-agent-multiturn.py)（覆盖全部 7 客户端画像 × 3 协议，开启 `--include-negative-contracts` 与 `--expect-upstream-paths`，满足 `failed_sessions == 0`、`client_retry_risk_count == 0`，且按 `D1=B1` `R05` 口径将 `missing_reasoning_summary_delta` 视为非阻塞 warning）；收件器通过不替代真实供应商通过。**当前状态：真机供应商批量多轮 135/135（[qwen-plus](../checks/2026-11-19-canonical-ir/p6-e2e-qwen-plus.json) `63/63` + 负向 `5/5`、[qwen-flash](../checks/2026-11-19-canonical-ir/p6-e2e-qwen-flash.json) `63/63`、[glm-5.3](../checks/2026-11-19-canonical-ir/p6-e2e-glm-5-3.json) `6/6`、[qwen3-vl-plus](../checks/2026-11-19-canonical-ir/p6-e2e-multimodal-qwen3-vl-plus.json) `3/3 HTTP 200`）与宿主/wazero 精确收件断言已通过；因未另建集群内独立受控 HTTP 收件器，按严谨标准保持未勾选**（待发布窗口按需补跑独立收件器）。
- [x] E03：实际发送、原始状态与 usage（含 `thinking_mode`/`cache_read_mode`）、百炼关联证据、客户公开 Profile 终态、attempt 事实与账务应用完整闭环：PG `model_execution_telemetry`（`call=405` 含 5 条负向 `400`，`attempt=400`）、`billing_fact_observations`（`accepted=800`，`fact_gaps=0`）、隔离租户钱包净扣减 `29,365`（`scale 10`）、Redis `billing:events` `pending=0`/`lag=0`，`client_retry_risk_count=0`、`wasm_critical_log_count=0`。
- [x] E04：旧不可变制品 `ai-proxy 2.0.93`/`2.0.94` 在库完整保留；4 条隔离 `cir-*` 路由、绑定、资产及临时租户/Key/用户（附注：首次清理波及的 2 个既有种子账号当场完整恢复）已全部清理，`NONE_REMAINING`，`12/12` Pod `Running` 且 `RESTARTS=0`；全链路最终封板仍以待办 `P03`/`E02` 独立收件器备注为准。

## 风险与控制

| 风险 | 具体影响 | 控制措施 |
| --- | --- | --- |
| 误把 `bak-dev` 源码合入或覆盖并行文档 | 引入约 2 万行废弃实验代码或覆盖 Higress 2.2.6+ / `2.0.94` 文档 | 严格以 `dev` @ `abc7a34a` 创建隔离 worktree，严禁合入 `bak-dev` 代码，保留主检出未跟踪预案与记录 |
| 同线与跨线 Qwen 兼容规则分叉或误删 `content[].cache_control`（`H3`） | 百炼 `/compatible-mode/v1/chat/completions` 显式缓存失效，且 `managed_execution.go:886` `s.cacheMode` 被误判为 `implicit` | 抽出单一 `qwenCompatibleChatPolicy` 供 `EncodeCanonicalRequest` 与 `sanitizeQwenCompatibleChatRequest` 共用（保留 `content[].cache_control`、仅剥离 `tools[]`/消息外层 `cache_control`），以 `T10`/`T24` 双轨对拍锁死 |
| 改变 Router 流式别名写失败合同 | 破坏 Issue #12 线上止血回归，导致已发流丢失 `response.completed` | 严格执行 B01 双支合同，保留 `responses_incident_test.go` 与 `managed_protocol_incident_test.go` 全量断言 |
| 空源 ID 漏落库或用无盐固定键 | Turn 2 `restoreManagedResourceReferences` MGET 报 `400`，或 `Seed()` 导致跨轮 ID 碰撞 | 执行 B02 带本轮唯一盐值的槽位 origin key，并以双轮/三轮回放回归锁死 |
| 移除 `r.chat` 后遗漏计量与估算耦合 | `thinking_mode`、未报告 usage 清零、流式缺 usage 估算文本或 Gemini/Moonshot 展示用量静默退化 | 执行 B05，在原始供应商流观测器内显式承接估算文本、`thinking` 位与 `ReadSupplierUsage`，跑通 `managed_metering_test.go` |
| 破坏 `2.0.94` Agent 兼容或本地 400 错误契约 | 导致 Copilot/Claude Code/Codex/Hermes 回退至 `400 server_error` 盲目重试 5 次或工具轮失败 | 完整继承 `managedPublicError` + `x-should-retry: false` + `canonical.RejectionError` 脱敏日志，落实 `H1–H3` 并用 `test-ai-agent-multiturn.py` 回归锁死 |
| 修改共享包波及兄弟插件 `.wasm` 或并发重发布触发网关 OOM（`O-03`/`O-05`） | `package-plugins.py` 报 `version_conflict`，或全量重发布触发网关 `5Gi OOMKilled` / 翻转 v1 路由触发 `503 projection_unready` | F07/F11 新建独立 `canonical.go` 隔离符号，P5 按实测 `.wasm` 变化精确升版（`ai-proxy 2.0.95+`）；P6 严格采用新建 clean v2 租户 + 单路由滚动验证 |
| 运行时因转换失败做“新旧路径自动回退” | 单次坏请求可能触发二次供应商调用与重复扣费 | 每份发布固定编译路径，运行时严禁失败重发旧路径；回退统一走旧不可变制品发布切换 |

## 关联资料

- [官方 API 语义核查与 36 条稳定规则](../2026-11-18-canonical-ir-official-api-research.md)。
- [ai-proxy 跨协议 AI Agent 兼容性修复、错误契约修正与影响范围评估（2.0.94）](2026-11-19-ai-proxy-cross-protocol-agent-compat.md)。
- [插件源码与完整交付入口](../../README.md)及[固定构建工具链清单](../../plugins/release/toolchains.json)。
- [Responses 字段保真历史](2026-11-04-responses-chat-fidelity.md)及[图像与函数完整历史](2026-11-04-responses-chat-history-vision.md)。
- [Higress 2.2.6+ 插件同步与发布协调预案](2026-11-19-higress-2.2.6-plugin-sync-and-release.md)及[跨项目 Higress v2.2.6 升级与同步确认方案](../../../docs/update-2.2.6/README.md)。
- [共享公开响应合同](../../../ocloudmodelfusion/docs/contracts/downstream-responses.md)及[响应模式映射合同](../../../ocloudmodelfusion/docs/contracts/downstream-response-profiles.md)。
- [本地测试环境与部署流程](../../../modelfusion-deploy/docs/local-test-environment.md)及[多轮 Agent 并发回归脚本](../../../modelfusion-deploy/scripts/test-ai-agent-multiturn.py)。
- [工作区计划总表](../../../docs/plans/README.md)。

## 进展记录

| 日期 | 进展与证据 | 下一步 |
| --- | --- | --- |
| 2026-11-18 | 用户选择 C，完成首轮 `9f9edf9d` 链路分析与初版方案编写 | 补充官方 API 逐项核查 |
| 2026-11-18 | 完成 OA/AN/DS/GE/SE 共 36 条官方规则核查，修订 R01—R09，补充 FN01—FN20、C01—C08、T01—T26 形成 v2 方案（暂存 `bak-dev` `2828f79c`） | 启动前做全仓基线、合同与依赖核查 |
| 2026-11-19 | 完成第三轮全链路源码与平台合同严审并升级为 v3（重锚 `a2036de2` / `ai-proxy 2.0.93`，合入 B01—B08、8 组合 `ResponseProfile` 与离线固定版本 `/home/cloudyi/go/bin/benchstat` 准备） | 跟进同日最新 `ai-proxy 2.0.94` 合入改动做增量复审 |
| 2026-11-19 | 完成第四轮基于最新 `dev` @ `abc7a34a`（`ai-proxy 2.0.94`）的全链路差异严审与交叉核验，升级定稿为 **v4** | 冻结基线并启动 P0—P6 实施 |
| 2026-11-19 | 完成 **P0–P5 实施、测试与基准打包**：基于 `abc7a34a` 落盘 `pkg/ai/canonical`、client/provider codec、`clientresponse`/`fixedtools` canonical 入口与主包全链路改造并提交 `4cb9d1b4`（12 Go 插件升版，`ai-proxy 2.0.95` Wasm SHA256 `412f557985a8473ee01b0d2543687520b2a99427b0592fd83b82d4e30b312955`）及 `16eaf8bf`（`ai-data-masking 2.0.8`），55/55 不可变制品入库；`ai-proxy` `517/3,289` 用例、11 兄弟模块、`make test` 136/136 与 T25 离线 SDK `8/8` 全绿；双 60s Fuzz `2,686,840` 次执行 0 crash；`benchstat`（[GOMAX=1](../checks/2026-11-19-canonical-ir/benchstat-gomax1.txt) / [GOMAX=4](../checks/2026-11-19-canonical-ir/benchstat-gomax4.txt)）全线显著改善 | 推 Harbor 并部署 `modelfusion-dev` 执行 P6 真机验收 |
| 2026-11-19 | 完成 **P6 `modelfusion-dev` 部署与隔离路由批量验收**：推送 `V2.2.1-dev-20261119-aiproxy2095@sha256:95d9afcbcbe446290f0c16259670f9caf1e60195e3f510eb0eab35a1841036c3` 并升级 Helm rev 28（`12/12` Pod `Running`，`152/152` `registered`）；按 `O-03`/`O-05` 隔离滚动发布 4 条 `cir-*` 路由并校验 Envoy ECDS/缓存 SHA256 一致；真机批量 135/135 正向 + 5/5 负向全绿，PG 遥测/账务与 Redis 消费闭环（`fact_gaps=0, pending=0`），临时路由/租户清理 `NONE_REMAINING` | 发布窗口按需补跑 `P03`/`E02` 独立集群收件器与 `T26` 10 分钟 Fuzz；合入 `main` 并随发布窗口推进灰度 |

## 完成记录

### 1. 代码提交、制品与部署基线（`2026-11-19`）

- **本地 `dev` 提交**：`4cb9d1b4734c726cba905075ad5845edd0fed903`（`feat(ai-proxy): implement strongly-typed canonical IR pipeline (2.0.95)`）与 `16eaf8bf091c473ffe4706a3e75622ff2d0c43c1`（`chore(release): bump ai-data-masking to 2.0.8 for immutable rebuild`），尚未 `git push` 远端。
- **不可变制品与镜像**：`ai-proxy 2.0.95`（`artifact_id=a293b0e2-350a-473d-94ac-bd4c2b9f1bc5`，`plugin.wasm` `26,444,506` bytes，SHA256 `412f557985a8473ee01b0d2543687520b2a99427b0592fd83b82d4e30b312955`）；Harbor 镜像 `registry.lc.wooveep.com:9980/modelfusion/plugin-server:V2.2.1-dev-20261119-aiproxy2095@sha256:95d9afcbcbe446290f0c16259670f9caf1e60195e3f510eb0eab35a1841036c3` 已部署至 `modelfusion-dev` Helm rev 28（`12/12` Pod `Running`，`152/152` `registered`，旧 `2.0.93`/`2.0.94` 不可变保留）。

### 2. P5/P6 验证与基准回执（`../checks/2026-11-19-canonical-ir/`）

- **单测、消费者与离线 SDK**：[测试汇总](../checks/2026-11-19-canonical-ir/ai-proxy-test-summary.json)（`517` 顶层 / `3,289` 含子测试与 wazero Wasm PASS）、[11 兄弟模块与制品核验](../checks/2026-11-19-canonical-ir/c08-consumers-and-b08-wasm-diff.json)（全绿 + `make test` `136/136`）、[T25 离线 SDK 消费](../checks/2026-11-19-canonical-ir/t25-sdk-consumption.json)（`8/8` PASS）。
- **Fuzz（T26）**：[60s Fuzz 回执](../checks/2026-11-19-canonical-ir/fuzz-60s.txt)（`FuzzCanonicalRequestBoundary` `2,634,892` 次 + `FuzzCanonicalSSEPartition` `51,948` 次，合计 `2,686,840` 次执行 0 crash；10 分钟长跑留待发布窗口按需补跑）。
- **性能对照（P01/P02）**：[基线 B 元数据](../checks/2026-11-19-canonical-ir/baseline-b-meta.json)、[B-gomax1](../checks/2026-11-19-canonical-ir/B-gomax1.txt) / [C-gomax1](../checks/2026-11-19-canonical-ir/C-gomax1.txt) → [benchstat-gomax1](../checks/2026-11-19-canonical-ir/benchstat-gomax1.txt)、[B-gomax4](../checks/2026-11-19-canonical-ir/B-gomax4.txt) / [C-gomax4](../checks/2026-11-19-canonical-ir/C-gomax4.txt) → [benchstat-gomax4](../checks/2026-11-19-canonical-ir/benchstat-gomax4.txt)（10 项全部 `p=0.000 n=10`，geomean `sec/op` `-55.29%` / `-55.94%`、`B/op` `-64.77%` / `-63.96%`、`allocs/op` `-59.27%` / `-59.25%`、`sec/event` `-63.52%` / `-64.63%`）。
- **P6 真机隔离路由验收（135/135 PASS + 5/5 负向 + 账务闭环）**：[cir-qwen-plus (openai_chat)](../checks/2026-11-19-canonical-ir/p6-e2e-qwen-plus.json)（`63/63` + `5/5` 负向、`8,458,454` tokens）、[cir-qwen-flash (dashscope_text)](../checks/2026-11-19-canonical-ir/p6-e2e-qwen-flash.json)（`63/63`、`1,767,149` tokens）、[cir-glm-5-3 (原生)](../checks/2026-11-19-canonical-ir/p6-e2e-glm-5-3.json)（`6/6`、`87,500` tokens）、[cir-qwen3-vl-plus (多模态)](../checks/2026-11-19-canonical-ir/p6-e2e-multimodal-qwen3-vl-plus.json)（`3/3 HTTP 200`）；PG `model_execution_telemetry`（`call=405`/`attempt=400`）、`billing_fact_observations`（`accepted=800`/`fact_gaps=0`）、Redis `billing:events` `pending=0` 与 Envoy 加载 SHA256 校验均已闭环，临时测试资产清理完毕（`NONE_REMAINING`）。
- **未单跑留存项（如实标 `[ ]`）**：`P03`（真机独立收件器并发 1/4/8 × 200 样本 p50/p95）与 `E02`（集群内独立受控 HTTP 收件器）未单跑，留待后续发布窗口按需补齐。
