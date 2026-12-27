# 路由设计（v1）

## 1. 目标

路由层的核心动作：**根据请求协议和模型名，查到一组有序候选上游**。

```
(protocol, model) ──查表──> []Target{instance, base_url, upstream_model, translated}
```

第一个候选是主实例，其余是备实例。主实例失败时按顺序往后切换。候选实例原生支持请求协议时直接透传，缺失时由 `internal/protocol` 自动完成跨协议请求与响应转换。

## 2. 两层模型

路由表由两层配置编译而成，二者的职责严格分离：

| 层 | 是什么 | 持有 |
|---|---|---|
| **Instance** | 物理上游接入点 | 地址、账号 Key、协议入口、**支持的上游模型名**、熔断参数 |
| **Model** | 逻辑模型 | 对外名、分流策略、候选「接入点 + 该接入点中的模型」链 |

这样划分的原因很实际：一个账号通常能提供多个模型，一个模型也常由多个账号提供 —— 这是**多对多**关系。把模型挂在账号下面（早期版本的做法）会导致「两个账号提供同一个模型」无法表达，把策略挂在账号下面则无法让不同模型用不同策略。

- **实例**不携带任何分流策略：同一个实例可以被任意多个模型引用，各模型自带策略与优先级。
- **模型名全局唯一**：同一个对外模型名只能定义一次，因此路由键 `(protocol, model)` 永远唯一。
- **能力与选择分离**：实例声明「能服务哪些上游模型名」（必填），每个候选再从中选择一个具体模型。加载和保存时校验候选模型确实被该接入点声明，把「挂错上游」挡在配置阶段。
- 候选的 `upstream` 是**必填**的，不同候选可以使用不同接入点上的不同模型名，例如对外 `glm-5.3-flash-cn` 可以映射到某个接入点里的 `glm-5.3-flash`。

## 3. 索引构建

启动或配置重载时，先把实例展开成路由就绪形态（内置端点在这里补齐协议入口），再遍历模型：

```go
for _, m := range models {
    for _, cand := range m.Instances {   // 已按 priority 升序
        inst := instances[cand.Instance]
        for _, ep := range inst.Endpoints {
            k := key{ep.Protocol, m.Name}
            idx[k] = append(idx[k], Target{
                Instance: inst.Name,
                BaseURL:  ep.BaseURL,
                Key:      inst.APIKey,
                UpstreamModel: cand.Upstream,
            })
        }
    }
}
```

**硬约束**：模型名全局唯一；每个候选的 `upstream` 必须出现在该候选接入点的 `models` 声明里。任一不满足都拒绝加载，报出具体位置。这样路由结果永远可预测。

候选链的顺序由 `priority` 决定（数字越小越优先），同优先级按配置顺序。

## 4. 查询

```go
func (r *Router) Resolve(protocol, model string) ([]Target, error) {
    if t, ok := (*r.snapshot.Load())[key{protocol, model}]; ok {
        return t, nil
    }
    return nil, &ModelNotFound{Model: model, Protocol: protocol}
}
```

`ModelNotFound` 会提示该模型是否存在于另一个协议，帮助用户改 base_url：

```
model "glm-4.6" is not configured for the OpenAI protocol;
it is available via the Anthropic endpoint (/anthropic)
```

## 5. 失败切换

候选链上的实例按顺序尝试。判定规则：

| 上游结果 | 是否切换 |
|---|---|
| 连接失败 / 超时 | 切换 |
| `5xx` | 切换 |
| `429` | 切换 |
| `4xx`（400 / 401 / 404 …） | **不切换**，原样透传给客户端 |
| 客户端断开 | 不切换 |

`4xx` 描述的是请求本身，换一个上游重试只会重复失败；`429` 与 `5xx` 描述的是上游，换一个实例可能成功。

**流式响应的边界**：切换只发生在拿到上游响应头之前。响应头一旦返回，网关已经把状态行写给了客户端，此时再换上游会让客户端收到两份 SSE 流，因此流中途断开只能报错，不重放。

每次尝试各记一条请求日志，失败的条目带上失败的实例名，因此事后能看出「为什么切了」。

## 6. 熔断

一个持续故障的实例不应该让每个请求都先付一次超时。实例级熔断参数：

- `max_fails`：连续失败多少次后跳过一次（默认 3）
- `cooldown_secs`：跳过多长时间（默认 30 秒）

熔断状态放在网关进程内，**不进路由快照** —— 否则每次改配置热重载都会把计数清零，刚被摘除的实例立刻复活，比没有熔断更糟。冷却结束后实例会被重新探测。

熔断是**物理层**的属性：某个实例连不上，对引用它的所有模型都是故障，所以参数挂在实例上而不是模型上。

## 7. 协议适配与跨协议转换

协议来自 URL 前缀，在 ingress 阶段确定。构建路由快照时，每个候选仍严格按配置的 `priority`（结合时间窗口、额度降级与分流策略）排序：

- **原生优先**：若候选实例具备请求协议的原生端点（如 OpenAI 请求命中带 OpenAI 端点的实例），保持零拷贝透传（`Translated: false`）。
- **自动转换**：若候选实例仅具备另一协议的端点，路由自动标记 `Translated: true`，由 `internal/protocol` 通过统一中间表示（IR）在转发层完成双向转换：
  - Anthropic Messages（`/anthropic/v1/messages`）↔ OpenAI Chat Completions（`/openai/v1/chat/completions`）
  - OpenAI Responses API（`/openai/v1/responses`）→ OpenAI Chat Completions / Anthropic Messages（未标记 `NoResponses` 的 OpenAI 上游仍先原生尝试 `/responses`，遇 `404/405/501` 自动降级翻译并缓存 10 分钟；翻译路径不支持有状态 `previous_response_id`，会明确返回 `400`）
- **流式聚合与截断保护**：翻译路径及标记了 `StreamOnly` 的上游（如 `workbuddy`）在承接非流式客户端请求时，内部以 `stream: true` 拉取上游 SSE 并聚合成完整 JSON；若上游在未发出合法终止信号前断流，网关返回 `502`（`upstream_stream_truncated`）而非残缺 `200`，并允许自动切换下一个候选。
- **专属端点边界**：`/openai/v1/images/generations` 与 `/openai/v1/embeddings` 使用 `NativeOnly: true`，仍严格要求原生 OpenAI 端点；`/anthropic/v1/messages/count_tokens` 在命中非 Anthropic 上游时于本地估算返回 `{"input_tokens": N}`。

## 8. 按时段调度候选（峰谷计费）

部分厂商在特定时段打折（DeepSeek 的错峰价是典型例子）。为了让网关在谷时自动切到便宜的厂商，
候选接入点可以挂**时间窗口**：

```yaml
schedule:
  timezone: "Asia/Shanghai"

models:
  - name: deepseek-chat
    instances:
      - name: deepseek
        upstream: deepseek-chat
        priority: 10
        windows:
          - start: "00:00"
            end: "08:00"
            priority: 0
      - name: glm
        upstream: glm-4.6
        priority: 1
      # only: true：这个候选只在窗口内参与路由，窗口外直接跳过
      - name: limited-quota
        upstream: deepseek-chat
        priority: 2
        windows:
          - start: "00:00"
            end: "08:00"
            only: true
```

### 8.1 判定规则

给定当前时刻 `t`（已换算到 `schedule.timezone`）：

| 步骤 | 规则 |
|---|---|
| 命中 | 窗口是左闭右开 `[start, end)`；`start > end` 视为跨天，此时 `t >= start \|\| t < end` |
| 生效优先级 | 命中窗口里所有 `priority` 的最小值；没有命中窗口带 `priority` 时取基础 `priority` |
| 可用性 | 候选若带 `only: true` 的窗口，则**仅**在命中某个 `only` 窗口时可用；否则恒可用 |
| 排序 | 按生效优先级升序稳定排序；相同则「命中了窗口的候选」在前，再相同则按基础优先级 |

`only: true` 与 `priority` 可以同时出现在一个窗口里：窗口内按窗口优先级排序，窗口外该候选不参与路由。

### 8.2 时区

`schedule.timezone` 是**全局唯一**的时区来源，所有窗口共用它：

- 默认 `Asia/Shanghai`；
- 支持 `"UTC"`、IANA 名称（如 `America/New_York`）、固定偏移（如 `+08:00`）；
- 时区名写错在加载配置时就报错，不会等到运行时才发现窗口整体偏移；
- 二进制内嵌了时区库，不依赖宿主机是否装了 tzdata。

选全局时区而不是每个窗口各自带时区，是因为一个部署只服务一个团队，峰谷时段也只有一个口径；
窗口里再写一遍时区只会带来不一致的风险。

### 8.3 生效时机

窗口判定发生在**每次请求解析候选链时**，不是靠定时器切换：

- 跨过时段边界后，下一个请求自动用新的顺序，不需要重启、不需要重载配置；
- 快照里保存的是编译后的窗口（起止分钟 + 覆盖优先级），运行时只做一次时间比较和一次小规模排序；
- 时区在加载配置时就解析成 `*time.Location` 并放进快照，运行时不做时区查表。

配置里的**基础优先级顺序**仍然保留：它既是窗口外的顺序，也是生效优先级相同时的兜底顺序。

### 8.4 边界情况

- 某个候选的窗口当前全部关闭 → 该候选被踢出候选链；若所有候选都被踢掉，请求返回 `503`
  （区别于「模型没配好」的 `404`）；
- 窗口只影响**候选链顺序**，不改变协议隔离：窗口不会把只提供 OpenAI 端点的实例塞进 Anthropic 入口；
- 一个请求在开始时确定候选链，之后即使跨过时段边界也不会中途换上游；
- 熔断与窗口正交：熔断管实例是否可用，窗口管实例排第几。

## 9. 额度感知路由与多策略分流

### 9.1 额度感知自动降级

内置编码套餐接入点（MiniMax、OpenCode Go、火山方舟 Coding Plan）的套餐额度由后台每 60 秒静默刷新并缓存在内存中，请求路径零 I/O。当某接入点的任一窗口（5 小时 / 每周 / 每月）标记为 `exhausted` 或已用比例 `>= 98%` 时，路由层会自动将该候选降级到候选链末尾（保留为最后兜底，不会无故返回 503），优先由仍有额度的接入点承接流量。

### 9.2 同优先级多账号分流（`strategy`）

不同有效优先级之间始终保持严格主备关系；当多个候选共享**同一有效优先级**（且同处于健康或降级状态）时，按模型的 `strategy` 字段决定排序：

| 策略 | 行为 |
|---|---|
| `failover`（默认） | 固定按配置顺序选主，失败时依次切到备选 |
| `sticky` | 按会话指纹（客户端会话头或「网关 Key + 对话前缀」哈希）将同一对话稳定映射到固定候选，在多账号间分摊流量的同时最大化 Prompt Cache 命中率 |
| `least_used` | 按当前已知套餐最高窗口已用百分比升序排列，优先把流量导给余量最充足的账号 |
| `round_robin` | 原子计数器轮询同优先级候选，其余候选顺次作为故障备选 |

无论选择哪种策略，所有活跃候选仍保留在返回的候选链中，上游失败时照常触发 failover。

## 10. 测试

- 表驱动：`(protocol, model)` → 期望候选链 / 未命中。
- 冲突检测：模型名重复 → 加载失败，错误包含重复的名字。
- 跨协议提示：模型只在另一协议存在时，错误信息给出提示。
- 候选链排序：按 `priority` 升序，同优先级按配置顺序。
- 候选上游名：同一模型的不同候选各自使用自己的 `upstream`，路由目标互不影响。
- 时间窗口：窗口内插队、窗口外回落、跨天窗口、`only` 排除、全部候选关闭时报 `503`。
- 失败切换：5xx / 429 切换、4xx 不切换、全部失败返回最后一个上游错误。
- 熔断：达到阈值后跳过实例，冷却结束后恢复。
- 热更新：替换快照后进行中的请求仍使用旧 Target。
