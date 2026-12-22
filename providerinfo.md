# SenseNova 模型目录与历史记录

2026-12-19 18:18（北京时间）查询 [SenseNova 模型接口](https://token.sensenova.cn/v1/models)，抽查的 3 个 API Key 返回相同的 7 个模型及下表字段。本次仅查询目录，未测试推理、额度或思考档位。

## 模型总览（2026-12-19）

| 模型 ID | 目录创建日期 | 输入 | 输出 | 上下文（Token） | 最大输出（Token） | 业务模式 |
|---|---|---|---|---:|---:|---|
| `sensenova-6.9-flash` | 2026-12-14 | 文本+图像 | 文本 | 1,048,576 | 393,216 | tokenplan + metered |
| `sensenova-u1.6-lite` | 2026-11-24 | 文本+图像 | 图像 | — | — | tokenplan + metered |
| `glm-5.3` | 2026-11-04 | 文本 | 文本 | 1,048,576 | 131,072 | tokenplan + metered |
| `sensenova-6.8-flash` | 2026-11-02 | 文本+图像 | 文本 | 1,048,576 | 131,072 | tokenplan + metered |
| `deepseek-flash` | 2026-10-21 | 文本+图像 | 文本 | 1,048,576 | 393,216 | tokenplan |
| `kimi-k3` | 2026-09-29 | 文本 | 文本 | 1,048,576 | 131,072 | tokenplan + metered |
| `sensenova-6.8-flash-lite` | 2026-08-11 | 文本+图像 | 文本 | 262,144 | 65,536 | tokenplan + metered |

目录创建日期取自 `created`，按 UTC+8 换算。业务模式取自 `businesses`。表中「—」表示接口未提供该数值。目录未提供价格、工具支持情况或模型修订版本，计费和可用额度以实际账号为准。

### DeepSeek Flash 版本

`deepseek-flash` 的目录记录创建于 10 月 21 日。[DeepSeek 更新日志](https://api-docs.deepseek.com/zh-cn/updates/) 于 12 月 14 日发布 V4.1 Flash 1214，[商汤平台公告](https://platform.sensenova.cn/_next/static/chunks/9823-34f982b55e1b7739.js) 于 12 月 18 日宣布该版本上线。调用沿用 `deepseek-flash`，仅凭 `created` 无法判断某次请求使用的具体版本。

## 适用范围与代理策略

[示例配置](config/providers.example.yaml) 将 P1、P2、P3 分别指向 `kimi-k3`、`glm-5.3`、`deepseek-flash`。其中只有 P3 在本次目录中声明支持图片输入。代理的 `GET /v1/models` 根据本地 OpenAI 配置生成，包含模型 ID 和路由别名。新增上游模型不会自动加入路由。

- 下方 `reasoning_effort` 表来自 OpenAI 兼容接口，不能直接当作 Anthropic `output_config.effort` 或 `thinking` 的合法值表。回环矩阵验证代理如何发包，不证明真实上游接受每种组合。
- 当前代理不会直接透传显式 `none`：OpenAI / Responses 按 `global.reasoning_effort_on_none` 替换档位，未配置时移除该控制；SenseNova OpenAI 存在明确档位时补充 `reasoning: true`。因此表中的「可关闭思考」描述历史直连能力，不是经过代理后 `none` 的保证。
- Anthropic 的显式 `thinking.type: disabled` / `output_config.effort: none` 使用相同策略。配置为 `max` 时写入原生 effort，原关闭状态改为 adaptive；已有启用的手动预算保留。策略留空则省略对应控制，使用上游默认，并非强制关闭。
- SenseNova OpenAI 的 `glm-5.3` 只保留 `low` / `high` / `max`，把 `minimal` / `medium` 映射为 `low`，其他未支持的明确档位映射为 `max`；此映射不用于 Anthropic 原生档位。各账号实际支持情况仍需真实上游验证。

配置、请求头和测试边界见 [README 配置参考](README.md#配置参考)。代理未提供图像生成 API，表中的图像生成模型仅供查询上游目录时参考。

## 当前目录未列出的模型（历史记录）

| 模型ID | 目录变化观测时间 | 原观测记录 |
|--------|-----------|-----------|
| `deepseek-v4-flash` | 2026-11-21 在列，12-19 未列出 | 1M/64K，文本→文本 |
| `sensenova-u1.5-lite` | 2026-11-21 在列，12-19 未列出 | 262K/64K，文本→图像 |
| `glm-5.2` | 2026-11-17~11-20 之间（11-17 列表尚在，11-21 已无；直连请求返回 400 `matched user group has no available model instance`） | 1M/128K 文本→文本；思考 7 档 |
| `deepseek-v4-pro` | 9-21 快照后、11-15 前 | 1M/64K；思考 8 档全量 |
| `deepseek-v4.1-flash` | 9-21 快照后、11-15 前 | 1M/64K；文本+图像输入；思考 8 档 |
| `sensenova-6.7-flash-lite` | 9-21 快照后、11-15 前（下架前已重定向至 6.8-flash-lite） | 262K/64K；文本+图像输入 |
| `sensenova-u1-fast` | 9-21 快照后、11-15 前 | 262K/64K；文本→图像输出 |

---

## 思考档位（历史实测，2026-09-28 起）

> 历史测试向 `/v1/chat/completions` 发送 `reasoning_effort: "invalid"`，从服务端的校验错误中提取档位枚举。通过参数校验或收到 HTTP 200 也无法单独证明指定档位实际生效。

| 模型 ID | 历史观测的 reasoning_effort | 档位数 | 允许 none |
|--------|------------------------|--------|-----------|
| `deepseek-flash` | `none` / `minimal` / `low` / `medium` / `high` / `xhigh` / `max` / `ultra` | 8 | ✅ |
| `glm-5.3` | `low` / `high` / `max` | 3 | ❌（无 `none`） |
| `kimi-k3` | `none` / `minimal` / `low` / `medium` / `high` / `xhigh` / `max` | 7 | ✅ |
| `sensenova-6.8-flash-lite` | `none` / `low` / `medium` / `high` / `xhigh` | 5 | ✅ |
| `sensenova-6.8-flash` | 未实测（2026-11-15 起新出现在列表） | — | — |
| `sensenova-6.9-flash` | 未实测 | — | — |
| `sensenova-u1.6-lite` | N/A（图像生成模型） | — | — |
| `deepseek-v4-flash`（本次未列出） | `none` / `low` / `medium` / `high` / `xhigh` | 5 | ✅ |
| `sensenova-u1.5-lite`（本次未列出） | N/A（图像生成模型） | — | — |
| `glm-5.2`（已下架） | `none` / `minimal` / `low` / `medium` / `high` / `xhigh` / `max` | 7 | ✅ |
| `deepseek-v4-pro`（已下架） | 8 档全量 | 8 | ✅ |
| `deepseek-v4.1-flash`（已下架） | 与 deepseek-flash 相同，8 档全量 | 8 | ✅ |
| `sensenova-6.7-flash-lite`（已下架） | 同 6.8-flash-lite | 5 | ✅ |
| `sensenova-u1-fast`（已下架） | N/A（图像生成模型） | — | — |

### 注意事项

- **挡位强度排序**：`none` → `minimal` → `low` → `medium` → `high` → `xhigh` → `max` → `ultra`
- **deepseek-v4-flash 与 deepseek-v4-pro 挡位不同**：Flash 仅 5 档（无 minimal/max/ultra），Pro 有 8 档（全量）
- **deepseek-flash / deepseek-v4.1-flash**：与 deepseek-v4-pro 相同，均为 8 档全量
- **glm-5.2 与 kimi-k3**：均为 7 档（无 ultra），挡位完全一致
- **glm-5.3 仅 3 档（low / high / max）且无 `none`**：无法关闭思考，最低档为 `low`（2026-11-04 报错枚举实测）
- **glm-5.3 图片输入会被静默忽略**：不报错、返回 200，但模型自述无多模态输入能力，答案基于纯文本生成——请按纯文本模型使用，勿向其发送图片（2026-11-04 实测）
- 所有模型流式响应的推理字段均为 `delta.reasoning_content`（2026-09-28 经 ai-proxy 链路实测，3 次采样共 80 个 chunk，`thinking_content` 出现 0 次；2026-11-04 补充实测 `glm-5.3` 同为该字段）；非流式同为 `reasoning_content`

---

## 变更记录

- 2026-12-19 相比 11-21 仍为 7 个模型。新增 `sensenova-6.9-flash`、`sensenova-u1.6-lite`，未再列出 `deepseek-v4-flash`、`sensenova-u1.5-lite`。`deepseek-flash` 恢复标注图像输入，最大输出从 64K 提升到 384K，业务模式仅列出 tokenplan。`kimi-k3` 最大输出从 64K 提升到 128K。`sensenova-6.8-flash` 上下文从 262,144 增至 1,048,576，最大输出从 64K 提升到 128K。
- 2026-11-21：重新请求 `/v1/models`（两个 API Key 结果一致）：列表收敛为 **7 个**。`glm-5.2` 已下架（11-17 尚在、11-20/21 已无；直连请求返回 400）；`kimi-k3`、`deepseek-flash` 输入模态确认为纯文本；`sensenova-6.8-flash` 在列（262K、文本+图像输入）。新增「已下架模型」对照表，移除模型标注见思考挡位表
- 2026-11-15 / 11-17（中间观测）：列表为 8 个（含 `glm-5.2`）；`sensenova-6.8-flash` 已在列；`deepseek-v4-pro`、`deepseek-v4.1-flash`、`sensenova-6.7-flash-lite`、`sensenova-u1-fast` 均已不在列表
- 2026-11-04：新增 `glm-5.3`（1M 上下文、128K 最大输出、fp8；思考挡位实测 `low`/`high`/`max` 共 3 档、无 `none` 无法关思考；接受图片但静默忽略，按纯文本登记；流式推理字段实测为 `delta.reasoning_content`）
- 2026-09-28：思考挡位数据更新为 API 报错枚举法实测结果，新增 `deepseek-flash`、`deepseek-v4.1-flash` 挡位信息；挡位由原来 4-6 档修正为 5-8 档（新增 `minimal`、`ultra` 等）
- 2026-09-28：`deepseek-flash` 输入模态由"文本"更正为"文本+图像"（实测支持图片输入），补充信息同步更新
- 2026-09-28：更正 `deepseek-v4-pro` 流式推理字段为 `delta.reasoning_content`（原记载 `delta.thinking_content` 经代理链路实测未复现）
- 2026-09-22：补充 `deepseek-v4.1-flash` 支持图片输入和多模态图片理解
- 2026-09-21：重新请求 `/v1/models`；新增 `deepseek-v4.1-flash` 和 `deepseek-flash`，二者均为 1M 上下文、64K 最大输出，并支持 `tools`、`json_mode`、`reasoning`
- 2026-09-03：`kimi-k3` 输入模态由"文本+图像"更正为"文本"（API 实测 `input_modalities: ["text"]`）；新增思考模式列
- 2026-09-03：从 `platform.sensenova.cn/docs` 官方文档提取各模型思考等级定义，整理为速查表
- 2026-09-03：`kimi-k3` 输入模态改回"文本+图像"（支持多模态图像理解）
