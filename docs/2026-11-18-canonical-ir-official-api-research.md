# 强类型 IR 的官方 API 语义核查

核查日期：2026-11-18。用途：为 [C 实施方案](plans/2026-11-18-ai-proxy-canonical-ir.md)提供可追溯的协议依据。本文记录官方语义和由此提出的设计／测试建议；不代表平台已经实现这些能力，也不代替供应商、模型、地域和 API 版本的实际验收。

## 适用版本与结论边界

OpenAI 依据当前官方 Chat Completions、Responses 参考及具体功能指南；Anthropic 的请求合同以明确选择 `version=2023-06-01` 的官方参考为基准，另查最新版与迁移说明。后续实现继续固定当前 `anthropic-version: 2023-06-01`；升级版本属于独立变更。官方模型或字段新增能力只作为能力判定依据，不自动扩大本轮覆盖范围。

源码分析基线由主方案记录。当前观察的 `test-sp003` 已到 `2227c344`，其 ai-proxy 文件与 `9f9edf9d` 相同；这是源码快照说明，不是官方协议证据。

## OpenAI

### OA01

**已确认：角色与独立指令。** Chat 的 `developer`、`system` 是独立角色；Responses 请求的 `instructions` 是可选 string/null，作为 system/developer 指令插入上下文，使用 `previous_response_id` 时不继承前次 instructions。不可因返回对象另有联合类型，就扩大请求解析类型。[Chat 创建参考](https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create)、[Responses 创建参考](https://developers.openai.com/api/reference/resources/responses/methods/create)。

建议：IR 保留角色、消息顺序和独立 instructions；developer→system 是出口兼容映射。测试同时传 instructions、developer、system 和 user，并区分“官方层级”与“目标只能表示 system”的降级。

### OA02

**已确认：Token 限制含义。** Chat `max_completion_tokens`、Responses `max_output_tokens` 均覆盖可见输出和推理 Token。Chat `max_tokens` 已弃用，且不适用于 o 系列；不能因字段都为整数就按名称无条件互换。[Chat 创建参考](https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create)、[Responses 创建参考](https://developers.openai.com/api/reference/resources/responses/methods/create)。

建议：保存原字段、存在性和限制范围；测试缺省、合法值、非法值及多个限制字段并存时的平台规则。目标的限制范围由其模型能力另判。

### OA03

**已确认：缺省、null 与 stop 联合类型。** Chat 多个标量字段声明为 optional 或 nullable，合法采样温度包含 0；`stop` 接受字符串或最多四项的字符串数组，模型适用性另有限制。[Chat 创建参考](https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create)。

建议：按字段表决定 null 的接受／归一化，不能全局把 null、缺省、0、false 合并。测试 stop 字符串与单元素数组的语义等价，以及空数组、超限、混合类型的明确结果。平台收窄须单独记录，不能写成官方拒绝。

### OA04

**已确认：strict 默认值有协议差异。** 官方建议使用 strict；严格 schema 有额外结构要求。省略 strict 时，Responses 尝试规范化为严格 schema，不兼容时回退并展示 `strict:false`；Chat 默认非严格。[函数调用指南](https://developers.openai.com/api/docs/guides/function-calling)。

建议：工具定义保存 strict 的 absent/false/true。测试跨协议转换不丢显式 false、不擅自改 schema；目标不支持严格约束时不得静默声称同等保证。

### OA05

**已确认：函数选择与并行。** 函数调用可以有多项；`parallel_tool_calls:false` 约束为零或一项，并不强制发生一次调用。Responses 的函数结果通过 `call_id` 关联，不能用 output item 的资源 ID 替代。[函数调用指南](https://developers.openai.com/api/docs/guides/function-calling)。

建议：分别表示 auto/none/required/named 和并行开关；测试两个并行调用、交错参数、空结果及 call_id 与 item_id 不同的夹具。

### OA06

**已确认：函数输出不只文本。** Responses 函数结果可为字符串，也可携带图像／文件；某些 reasoning 工具流程还须回传 reasoning items。[函数调用指南](https://developers.openai.com/api/docs/guides/function-calling)。

建议：平台当前只支持文本工具结果的跨协议路径继续明确拒绝多模态结果，不能写成“OpenAI 协议不支持”。工具输出字符串不应为获得统一结构而重新序列化。

### OA07

**已确认：推理可读内容与不透明状态不同。** reasoning items 可携带 `encrypted_content`；当前指南说明 store=false／ZDR 的无状态响应默认提供该内容，可用于后续回放。摘要和不透明状态不应互相替代。[推理指南](https://developers.openai.com/api/docs/guides/reasoning)。

建议：IR 区分明文、summary、opaque 与来源协议。原生回放保留完整条目；当前跨协议不能表达的状态明确拒绝或遵循已经登记的降级，不能将摘要当完整推理历史。

### OA08

**已确认：缓存指令按 API 和模型分层。** 当前缓存指南区分新模型的显式断点、最短 TTL 与旧 `prompt_cache_retention`；Responses 新模型支持 30m/12h，Chat 的请求参考对 TTL 另有限制。TTL 与最大保留策略不可混为一个字段。[缓存指南](https://developers.openai.com/api/docs/guides/prompt-caching)、[Chat 创建参考](https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create)。

建议：保留断点位置、请求级默认值和来源，不将 Anthropic cache_control 与 OpenAI 缓存指令直接复制。12h 等新值属于能力矩阵，不自动加入当前平台承诺。

### OA09

**已确认：图像表示与 detail。** 官方提供 URL、Base64 Data URL，并在相应接口支持 file_id；detail 取值依模型而异，当前指南包括 low/high/original/auto。[图像指南](https://developers.openai.com/api/docs/guides/images-vision)。

建议：保留来源形式、media type、detail 和图文顺序；跨协议 file_id 解析仍属平台范围外。不得因当前枚举只列旧值就声称官方没有 original，也不能未经能力登记直接向其他供应商发送该值。

### OA10

**已确认：Chat 增量定位。** SSE chunk 有 choice index，工具增量另有 tool index；id、name 可只在部分增量出现，参数内容可能暂时或最终不是合法 JSON。usage-only 终帧允许 choices 为空，include_usage 终态统计在中断时可能缺失。[Chat 流事件参考](https://developers.openai.com/api/reference/resources/chat/subresources/completions/streaming-events)、[Chat 创建参考](https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create)。

建议：以双索引维护状态，参数增量保留字符串，不逐片要求完整 JSON；生成结束与协议 [DONE]、用量可用性分别判断。测试 role 缺省、usage:null、空 choices 及 finish 后 usage。

### OA11

**已确认：Responses 的终态与定位。** response.completed、response.incomplete、response.failed 是不同事件；output_index、content_index、item_id、sequence_number 各有用途。函数参数 delta 与最终 arguments 是不同事件，reasoning item 的最终回放值应取 item.done。[Responses 流事件参考](https://developers.openai.com/api/reference/resources/responses/streaming-events)。

建议：EOF 只能说明传输结束，不能替代协议终态。测试不完整、失败、拒绝、多个 item 和最后增量／done 的关系，避免最终快照重复拼接。

### OA12

**已确认：服务端状态不是消息文本。** previous_response_id 与 Conversations 表达服务端对话状态，不等于客户端发送的完整消息历史。[对话状态指南](https://developers.openai.com/api/docs/guides/conversation-state)。

建议：同协议继续由已有原生路径处理；跨协议未提供状态解析能力时保持明确拒绝。普通无状态历史往返不构成已支持服务端状态的证据。

### OA13

**已确认：reasoning_text 的结构属于官方类型。** 官方 Python SDK 的 Responses reasoning 输入类型包含可选 `content:[{type:"reasoning_text",text:...}]`，同时要求 id、summary、type；不能把字段名本身标为非官方。[官方 reasoning 输入类型](https://raw.githubusercontent.com/openai/openai-python/main/src/openai/types/responses/response_reasoning_item_param.py)。

推论与平台边界：把 Qwen reasoning_content 合成为该结构，只能证明平台的 Responses 风格展示与本平台历史回放合同，不能证明 OpenAI 原生服务会把它作为原生推理状态接受。B 对 summary／encrypted 输入的拒绝是转换器收窄，不是 OpenAI 官方限制。测试须分别覆盖平台合成明文回放、原生 opaque 保留及跨协议拒绝。

## Anthropic

### AN01

**已确认：必须固定版本。** 2026-10-21 是一次正式 API 版本变更，迁移说明删除 temperature/top_p/top_k，即使传默认值也会拒绝；不能将最新页规则直接套到当前 2023-06-01 头。[API 迁移说明](https://platform.claude.com/docs/en/api/migration-2026-10-21)。

建议：能力键包含 API 版本和模型。当前方案不升级头；测试旧头仍保持当前采样合同，新版本作为未开放能力记录。

### AN02

**已确认：2023 版本请求。** 该版使用顶层 system，无 system 输入消息角色；max_tokens 可为 0，用于缓存预热而不生成内容。此 0 能力已出现在 2023 版本官方页，不能误记为仅新版本新增。[2023-06-01 创建参考](https://platform.claude.com/docs/en/api/messages/create?version=2023-06-01)。

建议：跨协议无等价预热能力时对 0 明确处理，禁止 omitempty 将其改为缺省后实际生成。system 的字符串／内容块形式保持顺序和缓存标记。

### AN03

**已确认：手动预算不是通用 Thinking 规则。** manual enabled 的 budget_tokens 至少 1024，通常低于 max_tokens；interleaved 模式有例外。budget 是目标，max_tokens 才是总输出硬上限；adaptive 与 effort 另有模型规则。[手动扩展推理指南](https://platform.claude.com/docs/en/build-with-claude/extended-thinking)。

建议：保留 mode、budget 和 effort，出口按模式／模型验证；不能统一应用 budget<max_tokens 或把 adaptive 换算成任意固定预算。

### AN04

**已确认：不透明推理须原样回放。** thinking.signature 与 redacted_thinking.data 是不透明数据；工具往返中应保留完整块，不把空明文但有签名的块当空内容删除。signature_delta 属于独立增量。[Thinking 指南](https://platform.claude.com/docs/en/build-with-claude/thinking)。

建议：内容类型和 opaque 元数据分开，原生回放保真；跨到其他供应商不声称签名可移植。已有明确降级记录与新支持能力分开验收。

### AN05

**已确认：缓存位置与 TTL。** 缓存前缀按 tools→system→messages 组织；cache_control 可设于请求或允许的块，默认 5m，也有 1h；混合时较长 TTL 在前。Thinking 块不能直接标 cache_control。[缓存指南](https://platform.claude.com/docs/en/build-with-claude/prompt-caching)。

建议：IR 保存作用域及精确位置，测试 system／工具定义／消息块、混合 TTL 和相邻块合并；禁止把所有缓存标记聚合到最后一条消息。

### AN06

**已确认：input_tokens 不含两类缓存量。** 总输入为 input_tokens + cache_creation_input_tokens + cache_read_input_tokens；缓存写入分项之和等于总写入量。[缓存指南](https://platform.claude.com/docs/en/build-with-claude/prompt-caching)。

建议：原始观测先保留三个量，再按目标展示合同投影；测试有缓存时不把 input_tokens 误当总输入，也不重复加上写入明细。

### AN07

**已确认：工具选择受模型／Thinking 限制。** auto/none/any/tool 不完全通用；manual Thinking 不支持强制 any/tool，一些新模型也拒绝强制调用。[工具定义指南](https://platform.claude.com/docs/en/agents-and-tools/tool-use/define-tools)。

建议：any→required 可作为受支持目标的意图映射，但不能绕过源／目标的能力校验。测试普通模式和 Thinking 模式的允许／拒绝组合。

### AN08

**已确认：工具结果有结构和顺序。** tool_result 用 tool_use_id 关联，必须紧跟对应 assistant 工具轮，且先于同一 user 内容中的其他文本；支持空结果、is_error 和多模态结果。[工具结果指南](https://platform.claude.com/docs/en/agents-and-tools/tool-use/handle-tool-calls)。

建议：普通 tool message 转换不能抹去错误标识或顺序；无等价表示的结果明确登记。测试空结果、错误结果、图像结果拒绝及插入无关消息的非法历史。

### AN09

**已确认：并行开关位于 tool_choice 内。** disable_parallel_tool_use:true 在 auto 下意味着至多一项，在支持 any/tool 的模型下才可结合强制选择保证一项；并行结果宜放同一 user 轮。[并行工具指南](https://platform.claude.com/docs/en/agents-and-tools/tool-use/parallel-tool-use)。

建议：IR 的并行布尔值只表达许可，调用数量还由选择策略决定。测试所有选择模式及两个并行结果的归组。

### AN10

**已确认：流式 usage 为累计值。** 流包含 message_start、块事件、message_delta、message_stop；可穿插 ping、error。message_delta usage 为累计计数；input_json_delta 是参数片段，最终工具 input 为对象。官方允许新增事件类型并要求平稳处理未知事件。[流式指南](https://platform.claude.com/docs/en/build-with-claude/streaming)。

建议：累计值覆盖更新而非逐片求和；未知扩展与损坏必需事件分开，未知事件不生成成功终态。测试 message_start 用量与最终覆盖、block 索引、error、缺 message_stop 和未知扩展。

### AN11

**已确认：图像来源是联合类型。** Claude 支持 Base64+media_type、URL，部分接口亦可使用 Files API 的 file_id；不同云平台限制不同。[图像指南](https://platform.claude.com/docs/en/build-with-claude/vision)。

建议：Base64 变 Data URL 时只构造规范前缀，不为转换再解码图片；URL 不自动下载。fixture 保留图文排列，供应商云平台和媒体格式能力单独记录。

### AN12

**已确认：严格工具是工具定义属性。** strict:true 与 name、input_schema 并列，保证输入满足受支持的 schema；不等于强制该工具一定被调用。[严格工具指南](https://platform.claude.com/docs/en/agents-and-tools/tool-use/strict-tool-use)。

建议：将 schema 约束与选择策略分开，测试 strict true/false/absent 的出口字段和不支持目标的结果；本次不新增未开放的严格工具能力。

## DashScope

### DS01

**已确认：原生 Token 预算按模型解释。** max_tokens 的限制范围可随模型及 Thinking 预算变化；max_completion_tokens 包含推理与回答且仅在指定模型支持。原生 HTTP 参数位于 parameters。[DashScope 原生参考](https://help.aliyun.com/zh/model-studio/qwen-api-via-dashscope)。

建议：编码器根据冻结模型能力选择字段，不能将所有来源预算统一写 parameters.max_tokens 并声称含义不变。夹具分别覆盖回答上限、总输出上限及不支持目标。

### DS02

**已确认：强制工具有能力限制。** required 与 named 的支持及保证受模型和 Thinking 模式限制，不能将 Anthropic any→Qwen required 视为一般等价。[Qwen 函数调用指南](https://help.aliyun.com/zh/model-studio/qwen-function-calling)。

建议：能力不足时明确拒绝或使用已经登记的降级；测试强制模式与 Thinking 交叉组合，不将供应商自行忽略约束当转换成功。

### DS03

**已确认：原生 SSE 与增量模式独立配置。** HTTP 使用 X-DashScope-SSE:enable 协商；incremental_output=false 为累计内容、true 为增量。SDK 默认值不能替代 raw HTTP 合同，部分 Thinking 模型要求增量模式。[流式指南](https://help.aliyun.com/zh/model-studio/stream)、[原生参考](https://help.aliyun.com/zh/model-studio/qwen-api-via-dashscope)。

建议：出站明确固定与 decoder 一致的模式；有 tools 不足以作为自动设 false 的条件。测试两个模式的同义结果与不支持模式的发送前结果。

### DS04

**已确认：缓存配置不通用。** 原生显式块缓存与 Responses 会话缓存使用不同配置，不能从请求缓存键或 TTL 推导为同一种机制。[上下文缓存指南](https://help.aliyun.com/zh/model-studio/context-cache)。

建议：保留断点及来源，不强行压为单一 cache option；只编码该出口已登记的缓存能力，跨机制不能保真的情况明确标记。

### DS05

**已确认：JSON 模式不等于 schema 约束。** json_object 不承诺满足任意 JSON Schema；json_schema 支持取决于模型和 Thinking 模式。[结构化输出指南](https://help.aliyun.com/zh/model-studio/qwen-structured-output)。

建议：分别表示 JSON 形状和严格 schema 意图；测试不支持目标时不静默退成 json_object，且不通过改写用户 schema 获得表面成功。

### DS06

**已确认：Thinking 参数与历史是独立语义。** mode、effort 和 budget 不能按供应商统一换算；原生历史 reasoning_content 与普通 content 分开，preserve_thinking 亦有模型能力要求。[深度思考指南](https://help.aliyun.com/zh/model-studio/deep-thinking)、[原生参考](https://help.aliyun.com/zh/model-studio/qwen-api-via-dashscope)。

建议：测试显式关闭、预算、历史推理和保留开关的实际出口，不从“模型名称看起来相似”推断支持。

## Gemini generateContent

### GE01

**已确认：保持既有接口家族。** generateContent／streamGenerateContent 使用有序 Part 联合类型；函数调用 args、函数结果 response 是对象，名称与可选 ID 有各自位置。thought 与不透明 thoughtSignature 分开。不能把 Interactions 的 step.delta 等事件套入此 codec。[generateContent 官方参考](https://aistudio.google.com/api-reference/generate-content)。

建议：对象参数在边界处理，保留 Part 顺序和签名；本次查阅未确认该家族具有 partialArgs 合同，不能据其他家族推定。测试函数参数对象、名称／ID、Thought 签名及未知块的能力处理。

### GE02

**已确认：用量不是简单两项相加。** promptTokenCount 包含 cachedContentTokenCount；candidatesTokenCount、thoughtsTokenCount 分列，totalTokenCount 还涉及 toolUsePromptTokenCount。[generateContent 用量参考](https://aistudio.google.com/api-reference/generate-content)。

建议：保留原始分项及总量，不能一律用 total-input 得出可计费输出；测试缓存、Thinking、工具提示量同时存在时不重复相加。

### GE03

**已确认：cachedContent 是模型相关资源。** 缓存资源与创建它的模型绑定，不等于其他协议的块级 cache_control。[缓存 API 参考](https://ai.google.dev/api/caching)。

建议：不能为凑齐 IR 字段而将 TTL／缓存键拼成资源名；没有现成合法资源的跨协议请求继续按能力拒绝或遵循已记录的兼容行为，不自动创建远端缓存。

### GE04

**已确认的适用边界：** generateContent 参数和结束原因需结合模型能力解释；最新文档枚举不能证明当前目标均支持。[generateContent 官方参考](https://aistudio.google.com/api-reference/generate-content)。

建议：保留未知原始 finishReason 并按当前终态合同处理，不自动判成功。模型家族、候选数及输出模态不在本次 IR 重构中扩张。

## SSE 传输规则

### SE01

**已确认：分帧与业务终态不同。** SSE 按 UTF-8 读取，处理 BOM、CR／LF／CRLF、多行 data，并由空行派发事件；EOF 不补派尚未完成的事件。[WHATWG SSE 解析规范](https://html.spec.whatwg.org/multipage/server-sent-events.html#parsing-an-event-stream)。

建议：测试 BOM、单 CR、逐字节 UTF-8、多 data 行、注释和无终止空行。平台将不完整生成流判错是自身的协议终态合同，不能写成“SSE 标准要求所有 EOF 都报错”；已接收完整业务终态后的正常 EOF 应与截断分开。

## 由官方语义导出的复审要求

以下为实施建议，不是官方为本平台提供的保证：

1. 验证应同时有官方合同期望值与既有平台合同期望值。B/C 差分只能发现行为变化，不能证明 B 的旧丢字段、整数精度或默认值行为正确。
2. 原生同协议能力与跨协议可转换能力分别登记。官方支持的 file_id、带签名推理、服务端状态、图像工具结果，不得因跨协议暂不支持而标记成官方限制。
3. 每条映射写清来源字段、IR 字段、目标字段、缺省／null／0／false 规则、丢失或降级条件、测试 ID；给“精确保留／兼容降级／本地拒绝／原生透传”不同标签。
4. HTTP 状态、实际传输结束、协议终态、生成 stop reason 和用量可用性分别记录；内容 IR 不生成计费事实。
5. 同一条规范事件流需做分片不变性测试，最终快照只用于一致性校验或补齐文档允许的缺省，不无条件再次追加。

## 尚需由实施和真实能力确认的事项

- 官方的语法和字段范围不能证明某一供应商兼容端点完整执行相同语义；每条已发布出口仍需按模型、地域和协议版本冻结能力。
- 官方文档不能证明本文所述零拷贝、Wasm 性能、内存峰值或重构收益；这些只由固定环境测量给出。
- 本轮研究没有实际调用供应商，没有升级 API 头或更改平台支持矩阵。源码实现与官方差异由实施方案单列处理。
